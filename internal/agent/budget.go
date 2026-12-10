package agent

import (
	"encoding/json"
	"math"
	"strings"
	"unicode/utf8"

	"xaihi/internal/llm"
	"xaihi/internal/store"
)

// 预算与压力：全项目唯一的"尺子"。
//
// 见 docs/DESIGN-COMPACTION.md §4.1。设计目标只有一个：
// **摘要触发、轻量裁剪、界面百分比、兜底闸，四处算出来的必须是同一个数。**
//
// 之前是三套：
//   - 摘要触发只算 Content（loop.go willSummarize）
//   - 轻量裁剪用 msgLen，且 tool_calls 参数按字节算（中文高估约 3 倍）
//   - 最终闸又自己用 wireLen + len(Arguments) 算一遍
//
// 工具密集型会话因此会漏触发：write 工具写 100KB 文件时，arguments 就有 100KB，
// 摘要触发完全看不到这部分。
//
// 单位一律 token；字符只在换算时出现（字符 ÷ 实测字符/token 比）。

const (
	msgOverheadTokens = 4    // 每条消息的角色标记/分隔符
	imageTokensPerImg = 1000 // 一张图。按张计，不按 base64 长度（API 也是按分辨率算固定档）
	minSafetyTokens   = 2048 // 安全余量下限
	safetyPct         = 2    // 安全余量占"窗口−输出"的百分比
)

// Budget：一次请求的预算（token）。
type Budget struct {
	Window    int     // W 上下文窗口
	Output    int     // O 本次回复预留
	Safety    int     // S 安全余量（估算误差 + 下一条消息）
	Input     int     // B = W − O − S，可输入预算
	Threshold int     // T = B × compact_pct%，压缩触发点
	Ratio     float64 // r 字符/token（本会话实测值，回退 2.0）
}

// Pressure：一次请求的压力分项（token）。
//
// 分项只用于展示与排查；判定一律用 Total。
// Total 是"把这些东西原样发出去会有多大"，不是对 c.Messages 的估算。
type Pressure struct {
	System     int // system prompt（含人格/记忆/wiki）
	Checkpoint int // 当前摘要（作为一条 user 消息发出去）
	Tools      int // 工具 schema
	Clock      int // 时钟注入（每 10 分钟一条）
	Messages   int // 正文 + tool_calls 参数 + tool 结果 + reasoning
	Images     int // 图片（按张）
	Total      int // 合计 = 上面全部（Images 已含在 Messages 之外单独计）
}

// budgetOf：按 profile 与会话比例算出这次的预算。
//
// W 优先取 profile.context_window；没有就用上游 /v1/models 的 n_ctx；再不行 131072。
// 注意这里**不含**"配置错误校验"（例如 max_tokens_out 接近窗口），那是另一层的事。
func (a *Agent) budgetOf(c *store.Conversation) Budget {
	ratio := a.ratioOf(c)
	o := a.maxTokensOut()
	cp := a.CompactPct()
	// 只在 profile 里读，**不问上游**：budgetOf 在每轮热路径上被调用多次，
	// 走 ContextWindow() 会发 HTTP（测试里还会吃掉 mock 的响应）。
	switch {
	case a.profile.MaxPromptTokens > 0:
		// 显式给了输入上限：它就是预算，不再另扣余量（和旧 maxTokens 语义一致）
		b := a.profile.MaxPromptTokens
		return Budget{Window: b + o, Output: o, Safety: 0, Input: b, Threshold: b * cp / 100, Ratio: ratio}
	case a.profile.ContextWindow > 0:
		w := a.profile.ContextWindow
		base := w - o
		if base < minSafetyTokens*2 {
			base = minSafetyTokens * 2
		}
		safety := base * safetyPct / 100
		if safety < minSafetyTokens {
			safety = minSafetyTokens
		}
		b := w - o - safety
		if b < minSafetyTokens {
			b = minSafetyTokens
		}
		return Budget{Window: w, Output: o, Safety: safety, Input: b, Threshold: b * cp / 100, Ratio: ratio}
	default:
		// 没配窗口：沿用旧口径的兜底值，把输出预留扣掉后当作可输入预算
		b := defaultMaxPromptTokens - o
		if b < minSafetyTokens {
			b = minSafetyTokens
		}
		return Budget{Window: b + o, Output: o, Safety: 0, Input: b, Threshold: b * cp / 100, Ratio: ratio}
	}
}

// costText：字符数换算成 token。
func costText(s string, ratio float64) int {
	if s == "" {
		return 0
	}
	if ratio < 0.5 {
		ratio = fallbackCharsPerToken
	}
	return int(math.Ceil(float64(utf8.RuneCountInString(s)) / ratio))
}

// costContent：一条消息的 content 折算成 (token, 图片张数)。
// content 有两种形态：纯字符串，或多模态块数组。
func costContent(v any, ratio float64) (tokens, images int) {
	switch t := v.(type) {
	case string:
		return costText(t, ratio), 0
	case []map[string]any:
		for _, p := range t {
			if s, ok := p["text"].(string); ok {
				tokens += costText(s, ratio)
			}
			if _, ok := p["image_url"]; ok {
				images++
			}
		}
	}
	return tokens, images
}

// costPart：system / 摘要这种"单独一条消息"的开销。
// 必须和 costMessage 一样带上消息开销，否则 wire 与 conv 两种口径会差几十 token。
func costPart(s string, ratio float64) int {
	if s == "" {
		return 0
	}
	return costText(s, ratio) + msgOverheadTokens
}

// costMessage：一条消息的完整开销（不含图片档位以外的额外项）。
func costMessage(m llm.Message, ratio float64) (tokens, images int) {
	t, imgs := costContent(m.Content, ratio)
	tokens = t + msgOverheadTokens
	images = imgs
	for _, tc := range m.ToolCalls {
		// 用 rune 而不是字节：中文参数按字节算会高估约 3 倍。
		tokens += costText(tc.Function.Arguments, ratio) + costText(tc.Function.Name, ratio)
	}
	// 思考回传：两个字段只会填一个（见 llm.Message 注释）
	tokens += costText(m.ReasoningContent, ratio) + costText(m.Reasoning, ratio)
	return tokens, images
}

// pressureOfWire：对"真正要发出去的消息数组"计算压力。
//
// 这是权威版本：入参就是即将 JSON 化的那份 msgs。system 与摘要也在里面
// （它们是 msgs 的第一、二条），这里额外拆出来只为展示。
func (a *Agent) pressureOfWire(msgs []llm.Message, specs any, ratio float64) Pressure {
	var p Pressure
	for _, m := range msgs {
		t, imgs := costMessage(m, ratio)
		p.Messages += t
		if imgs > 0 {
			p.Images += imgs * imageTokensPerImg
		}
	}
	if specs != nil {
		if b, err := json.Marshal(specs); err == nil {
			p.Tools = costText(string(b), ratio)
		}
	}
	p.Total = p.Messages + p.Images + p.Tools
	return p
}

// splitSystemCheckpoint：把 system / 摘要从 Messages 里剥出来，只影响展示。
// **只用于 pressureOfWire**：那里 system 与摘要已经在 msgs 里被算进 Messages。
// Total 不动，所以不会因为拆分而改变判定。
func splitSystemCheckpoint(p *Pressure, system, summary string, ratio float64) {
	p.System = costPart(system, ratio)
	if summary != "" {
		p.Checkpoint = costPart("[更早对话的摘要]\n"+summary, ratio)
	}
	p.Messages -= p.System + p.Checkpoint
	if p.Messages < 0 {
		p.Messages = 0
	}
}

// pressureOfConv：按会话算压力，不需要先 toWire。
//
// 供"是否该摘要"的判断使用：那时还没有拼装消息，也不该为了量尺寸去读图片、
// 走一遍 toWire（图片会被 inline 成 base64）。这里直接数 store.Message，
// 与 pressureOfWire 共用 costText / costContent，口径一致。
func (a *Agent) pressureOfConv(c *store.Conversation, system string, specs any) Pressure {
	ratio := a.ratioOf(c)
	var p Pressure
	for _, m := range liveMessages(c) {
		t := costText(m.Content, ratio) + msgOverheadTokens
		for i := range m.ToolCalls {
			t += costText(m.ToolCalls[i].Function.Arguments, ratio) +
				costText(m.ToolCalls[i].Function.Name, ratio)
		}
		t += costText(m.Reasoning, ratio)
		if n := len(m.Images); n > 0 {
			p.Images += n * imageTokensPerImg // 只记在 Images，别在 Messages 里再算一遍
		}
		p.Messages += t
	}
	if specs != nil {
		if b, err := json.Marshal(specs); err == nil {
			p.Tools = costText(string(b), ratio)
		}
	}
	p.System = costPart(system, ratio)
	if c.Summary != "" {
		p.Checkpoint = costPart("[更早对话的摘要]\n"+c.Summary, ratio)
	}
	p.Total = p.System + p.Checkpoint + p.Messages + p.Images + p.Tools
	return p
}

// pressureString：给日志/错误信息用的一行摘要。
func (p Pressure) String() string {
	return strings.Join([]string{
		"system=" + itoa(p.System),
		"checkpoint=" + itoa(p.Checkpoint),
		"tools=" + itoa(p.Tools),
		"clock=" + itoa(p.Clock),
		"msgs=" + itoa(p.Messages),
		"images=" + itoa(p.Images),
		"total=" + itoa(p.Total),
	}, " ")
}

func absInt(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// wireChars：这条 wire 的字符数（**不含图片**）与图片张数。
//
// 用途只有一个：用上游返回的 prompt_tokens 反推"字符/token"比。
// 图片必须排除——它按张计固定 token，若把 base64 算进字符数，比例会荒谬地偏大。
func wireChars(msgs []llm.Message) (chars, images int) {
	for _, m := range msgs {
		switch c := m.Content.(type) {
		case string:
			chars += utf8.RuneCountInString(c)
		case []map[string]any:
			for _, b := range c {
				if t, ok := b["text"].(string); ok {
					chars += utf8.RuneCountInString(t)
				}
				if _, ok := b["image_url"]; ok {
					images++
				}
			}
		}
		for _, tc := range m.ToolCalls {
			chars += utf8.RuneCountInString(tc.Function.Arguments) + utf8.RuneCountInString(tc.Function.Name)
		}
		chars += utf8.RuneCountInString(m.ReasoningContent) + utf8.RuneCountInString(m.Reasoning)
	}
	return chars, images
}

// headTailRunes：超过 n 个字符时，取前半 + 后半（各一半）。
// 摘要输入用它取样：日志类内容的结论往往在末尾，只留尾部同样会丢，只留头部更会丢。
func headTailRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	half := n / 2
	return string(r[:half]) + "\n…\n" + string(r[len(r)-half:])
}
