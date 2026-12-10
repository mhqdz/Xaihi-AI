package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"xaihi/internal/clock"
	"xaihi/internal/config"
	"xaihi/internal/journal"
	"xaihi/internal/llm"
	"xaihi/internal/logx"
	"xaihi/internal/memory"
	"xaihi/internal/store"
	"xaihi/internal/todo"
	"xaihi/internal/tools"
	"xaihi/internal/watch"
)

// 工具循环：最多 8 轮，避免模型自己绕不出来。

// maxChars：该 profile 的上限，未配则用全局默认
// 上下文口径统一用 token：
//
//	· 配置项是 token（max_prompt_tokens）
//	· 内部按 charsPerToken 估算字符数，用于实际裁剪（模型侧没有分词器可调）
const (
	defaultMaxPromptTokens = 105000 // 默认输入上限（模型窗口 131072 的 ~80%）
	imageTokenCost         = 1000   // 一张图的固定 token 档位（按分辨率，不按字节）
	fallbackCharsPerToken  = 2.0    // 没测过时的保守回退；实测值存在会话上（见 ratioOf）。
	// 原来是 1.8（中英混合经验值），对代码/英文/base64 高估 2.2 倍；
	// 宁可估少靠 headroom 兜，也不要估多把历史砍光。
)

func (a *Agent) maxTokens() int {
	if a.profile.MaxPromptTokens > 0 {
		return a.profile.MaxPromptTokens
	}
	// 没显式配就按窗口推导：能发的输入 = 窗口 − 输出上限。
	// 原来是退回常量 105000（按 131072 窗口定的），于是 512K 窗口的模型
	// 也只有 105K 的输入预算 —— 界面上填了窗口大小却不起作用。
	// 只读 profile 里的值，不在这里问上游：maxTokens 在每轮热路径上，
	// 走 ContextWindow() 会发 HTTP（测试里还会吃掉 mock 的响应）。
	// 窗口由界面选模型时从上游列表自动填入，保存时校验必填。
	if cw := a.profile.ContextWindow; cw > 0 {
		if b := cw - a.maxTokensOut(); b > 0 {
			return b
		}
	}
	return defaultMaxPromptTokens
}

// MaxTokens：该 profile 的输入 token 上限（供接口展示）
func (a *Agent) MaxTokens() int { return a.maxTokens() }

// maxTokensOut：单次生成上限（含思考），默认 8192 —— 防止上游无限思考
func (a *Agent) maxTokensOut() int {
	if a.profile.MaxTokensOut > 0 {
		return a.profile.MaxTokensOut
	}
	return 8192
}

// reasoningBudget：单轮思考 token 预算（默认 4096）—— 引擎默认是"不限"，会跑飞
// reasoningEffort：openai 兼容的云端不认本地扩展时按需省略（provider=openai 仍发标准 effort）
func (a *Agent) reasoningEffort() string {
	if a.profile.Resolve().Provider == "openai" {
		switch a.profile.ReasoningEffort {
		case "", "none":
			return ""
		}
	}
	return a.profile.ReasoningEffort
}

// reasoningBudgetParam：Strata 扩展字段，只有本地/未知 provider 才发
func (a *Agent) reasoningBudgetParam() int {
	if a.profile.Resolve().Provider == "openai" {
		return 0
	}
	return a.reasoningBudget()
}

func (a *Agent) reasoningBudget() int {
	if a.profile.ReasoningBudget > 0 {
		return a.profile.ReasoningBudget
	}
	return 4096
}

// ratioOf：本会话实测的"字符 / token"。
//
// 写死常数必然错：中文会话实测 2.31、带英文/代码的会话 1.68~4 都见过。
// 估大了 → 压缩阈值落在窗口之外，永远不触发，会话一路涨到超窗；
// 估小了 → 提前砍掉一半历史。所以每轮用上游返回的 usage.prompt_tokens 折算。
// 还没测过时用 2.0（偏保守：宁可早一点压缩，也不要把窗口算大）。
func (a *Agent) RatioOf(c *store.Conversation) float64 { return a.ratioOf(c) }

func (a *Agent) ratioOf(c *store.Conversation) float64 {
	if c != nil && c.CharsPerToken > 0.5 && c.CharsPerToken < 12 {
		return c.CharsPerToken
	}
	return fallbackCharsPerToken
}

// ContextWindow：该模型的窗口（tokens）
//
//	优先 profile.context_window → 上游 /v1/models 的 meta.n_ctx → 131072
func (a *Agent) ContextWindow() int {
	if a.profile.ContextWindow > 0 {
		return a.profile.ContextWindow
	}
	// 三层拼起来：接口给地址、模型给 id 和窗口、profile 只给运行参数
	r := a.profile.Resolve()
	base, key, model := a.cfg.BaseURL, a.cfg.APIKey, a.cfg.Model
	if r.BaseURL != "" {
		base = r.BaseURL
	}
	if r.ModelID != "" {
		model = r.ModelID
	}
	if r.APIKey != "" {
		key = r.APIKey
	}
	if n := llm.ContextWindow(base, key, model); n > 0 {
		return n
	}
	return 131072
}

// CompactPct：达到上限的百分之几时做压缩/摘要（默认 80）
func (a *Agent) CompactPct() int {
	if a.profile.CompactPct > 0 && a.profile.CompactPct < 100 {
		return a.profile.CompactPct
	}
	return 80
}

// flushInterjects：把队列中尚未消费的插话落库（作为 user 消息）。
// 场景：本轮没有工具轮次可插入，插话没有机会被 Drain ✓ 不落库就会丢/延迟到下一次请求。
func (a *Agent) flushInterjects(t *Turn) {
	c := t.Conv
	n := 0
	for _, text := range t.drainInterjects() {
		if strings.TrimSpace(text) == "" {
			continue
		}
		c.Messages = append(c.Messages, store.Message{Role: "user", Content: text})
		n++
	}
	if n > 0 {
		logx.Check("插话落库", a.st.Save(c))
	}
}

// SendWithTools 带上工具跑一轮（含多轮工具调用）。并行执行同一轮里的多个工具。
// buildSystem 组装**稳定前缀**：人格 → 日记提示 → 待办 → 记忆。
//
// 这里的东西必须是"慢变"的 —— 系统提示位于请求最前面，KV 缓存按前缀匹配，
// 里面只要有一个字变了，后面全部作废（实测 14 万 token 的会话因此每轮重读 75 秒）。
// 所以**不要往这里加时间/随机值/每轮统计**：时间走 injectClock 的尾部注入。
// clock_test.go 有一条断言盯着这件事。
func (a *Agent) buildSystem(c *store.Conversation, memText string) string {
	if a.cfg.System == "" && a.profile.System == "" && c.Summary == "" && memText == "" {
		return ""
	}
	sys := a.cfg.System
	if a.profile.System != "" {
		if strings.TrimSpace(sys) != "" {
			sys += "\n\n"
		}
		sys += a.profile.System
	}
	if jh := a.journalHint(); jh != "" {
		sys += "\n\n" + jh
	}
	if td := a.todoText(); td != "" {
		sys += "\n\n" + td
	}
	if memText != "" {
		if strings.TrimSpace(sys) != "" {
			sys += "\n\n"
		}
		sys += memText
	}
	return a.guardSystem(sys)
}

// images：用户随消息附带的图片（data URL）。挂到那条 user 消息上，
// 进入请求时由 toWire 拼成多模态 content；之后按现有的"只保留最后一张图"
// 规则，更早的会被剥成文字占位（压缩先不做，先跑通）。
func (a *Agent) SendWithTools(ctx context.Context, t *Turn, text string, images []string,
	onDelta func(content, reasoning string), onTool func(name, args string, result any, ms int64)) error {
	c := t.Conv
	// 会话 id 作为网关要的"稳定会话"（如 x-opencode-session）：
	// 同一个会话每轮都带同一个值，跨轮才谈得上路由与提示缓存。
	// **放在请求里**而不是写共享的 llm.Client —— Agent 按 profile 缓存，
	// 两个会话并发时会把 A 的 id 发给 B 的请求。
	reg := tools.ForProfile(tools.Registry(), a.profile)
	specs := tools.SchemaJSON(reg)

	c.Messages = append(c.Messages, store.Message{Role: "user", Content: text, Origin: t.origin(), Images: images})
	if c.Title == "新会话" || c.Title == "" {
		t := strings.TrimSpace(text)
		if r := []rune(t); len(r) > 24 {
			t = string(r[:24]) + "…"
		}
		c.Title = t
	}
	// 用户消息立刻落盘：请求被中断也不会丢这句。
	// 这里不能吞错误 —— 起点都没写进去，后面跑完整轮也只是在烧模型，
	// 而且前端拿到的 meta 里 conv_id 会是空的（新建会话的 ID 就是 Save 分配的）。
	if err := a.st.Save(c); err != nil {
		return fmt.Errorf("保存用户消息失败：%w", err)
	}

	limit := t.maxRounds()
	lastSig, sameCallStreak := "", 0
	keep := a.profile.KeepMessages
	if keep <= 0 {
		keep = a.cfg.KeepMessages
	}
	// 记忆是否注入由人格 profile 决定；纯执行 profile 不该带着"她"的记忆。
	// 整个回合算一次：每轮重算既浪费，又会让摘要阈值与真正发出去的东西对不上。
	memText := ""
	if a.mem != nil {
		memText = a.mem.Render(memory.BudgetFor(a.profile.ContextWindow))
	}
	sys := ""
	if a.cfg.System != "" || a.profile.System != "" || c.Summary != "" || memText != "" {
		sys = a.buildSystem(c, memText)
	}
	// 摘要压缩每个回合**最多做一次**（原来在工具轮循环里，超阈值会话的每个
	// 工具轮都会额外调一次摘要模型；而且每次重算 Summary → 系统提示前缀每轮
	// 都变，KV 缓存全废）。下面 maybeSummarize 自己会判断阈值与新增量。
	// 只有真会摘要时才报 compacting。
	if a.willSummarize(c, sys, specs) {
		t.stage("compacting")
		logx.Check("摘要压缩", a.maybeSummarize(ctx, c, keep, sys, specs))
	}
	for round := 0; round < limit; round++ {
		// 中途插话：把用户新消息插进本轮上下文（模型这一轮就能看到）
		for _, text := range t.drainInterjects() {
			if strings.TrimSpace(text) == "" {
				continue
			}
			c.Messages = append(c.Messages, store.Message{Role: "user", Content: text})
			t.interject(text)
		}
		t.stage("generating")
		beforeChars := 0
		for _, m := range c.Messages {
			beforeChars += wireLen(m.Content)
		}
		msgs, compacted := a.buildSurface(c, reg, keep)
		afterChars := 0
		for _, m := range msgs {
			afterChars += wireLen(m.Content)
		}
		if compacted {
			logx.Info("compact conv=%s total=%d surface=%d chars=%d->%d budget_tok=%d",
				c.ID, len(c.Messages), len(msgs), beforeChars, afterChars, a.budgetOf(c).Threshold)
		}
		if sys != "" {
			pfx := make([]llm.Message, 0, 2)
			pfx = append(pfx, llm.Message{Role: "system", Content: sys})
			if c.Summary != "" {
				pfx = append(pfx, llm.Message{Role: "user", Content: "[更早对话的摘要]\n" + c.Summary})
			}
			msgs = append(pfx, msgs...)
		}
		// 时间感：作为**尾部临时消息**注入，不落库、不进系统提示。
		// KV 缓存按前缀匹配，把每轮都变的东西放最后，前面的历史才能命中。
		// 限流 10 分钟（DSH 的 time-context 也是这个量级）：每条注入都会多占几十 token，
		// 密到每轮一条没有意义。
		bd := a.budgetOf(c)
		p := a.pressureOfWire(msgs, specs, bd.Ratio)
		if cm := a.injectClock(c); cm != nil {
			msgs = append(msgs, *cm)
			p.Clock = costText(cm.Content.(string), bd.Ratio)
			p.Total += p.Clock
		}
		splitSystemCheckpoint(&p, sys, c.Summary, bd.Ratio)
		if p.Total > bd.Input {
			return fmt.Errorf("请求已达 %d token（可输入预算 %d = 窗口 %d − 输出 %d − 余量 %d）：%s；建议新开会话",
				p.Total, bd.Input, bd.Window, bd.Output, bd.Safety, p.String())
		}
		var content, reasoning strings.Builder
		var reasonStart, reasonMs int64
		var calls []llm.ToolCall
		// 流式预分配：第一条正文到达时先 INSERT 一条 running 行占住 seq，
		// 之后每 1s 落一次盘。进程被 kill 时库里至少留一条 failed，而不是整条丢失。
		pendingSeq := 0
		var lastFlush time.Time
		convID64, _ := strconv.ParseInt(c.ID, 10, 64)
		flushPending := func(status string) {
			if pendingSeq == 0 || convID64 == 0 {
				return
			}
			logx.Check("流式检查点落库", a.st.UpdateMessage(convID64, pendingSeq, strings.TrimSpace(content.String()), reasoning.String(), reasonMs, status))
		}
		t.stage("generating")
		stats, err := a.llm.StreamWithTools(ctx, llm.ChatRequest{Model: a.ModelID(), Messages: msgs, Tools: specs, MaxTokens: a.maxTokensOut(),
			ReasoningEffort: t.effort(a.reasoningEffort()), ReasoningBudget: a.reasoningBudgetParam(), SessionID: c.ID},
			func(ch llm.Chunk) error {
				if ch.Done {
					return nil
				}
				now := time.Now().UnixMilli()
				if ch.Reasoning != "" && reasonStart == 0 {
					reasonStart = now
				}
				if ch.Delta != "" && reasonStart != 0 && reasonMs == 0 {
					reasonMs = now - reasonStart
				}
				content.WriteString(ch.Delta)
				reasoning.WriteString(ch.Reasoning)
				if ch.Delta != "" && pendingSeq == 0 && convID64 != 0 {
					if seq, e := a.st.InsertPending(convID64, "assistant"); e == nil {
						pendingSeq = seq
						lastFlush = time.Now()
						t.seq(seq)
					}
				}
				if pendingSeq != 0 && time.Since(lastFlush) >= time.Second {
					flushPending("running")
					lastFlush = time.Now()
				}
				if onDelta != nil && (ch.Delta != "" || ch.Reasoning != "") {
					onDelta(ch.Delta, ch.Reasoning)
				}
				return nil
			}, &calls)
		// 收尾计时：这一轮结束（正常结束、只有 tool_calls、或被中断）时停表，
		// 否则工具轮（没有 content 增量）会永远是 0 ✓
		// 用量是本轮返回值，不再从共享 Client 读（并发会串台）。
		t.stats(stats)
		if reasonStart != 0 && reasonMs == 0 {
			reasonMs = time.Now().UnixMilli() - reasonStart
		}
		// 用上游返回的真实 prompt_tokens 校准本会话的"字符/token"比例。
		// 这是整套大小计算里唯一的实测值：压缩阈值、界面进度都靠它，
		// 写死常数会让中文会话低估 2 倍以上（压缩永不触发）。
		chars, imgs := wireChars(msgs)
		if b, err2 := json.Marshal(specs); err2 == nil {
			chars += len([]rune(string(b))) // 工具 schema 也是真正发出去的一部分
		}
		imgTok := imgs * imageTokensPerImg
		if err == nil && stats.PromptTokens > imgTok && chars > 0 {
			real := stats.PromptTokens - imgTok
			if r := float64(chars) / float64(real); r >= 0.5 && r <= 12 {
				c.CharsPerToken = r
			}
			// 估算偏差：这是"安全余量 S 该多大"的唯一实测依据。
			// 现在超过 5% 才记一行，攒够数据后把 S 改成自适应（文档 §4.1）。
			if d := stats.PromptTokens - p.Total; absInt(d) > maxInt(500, p.Total/20) {
				logx.Warn("pressure 偏差 conv=%s est=%d actual=%d delta=%+d [%s]",
					c.ID, p.Total, stats.PromptTokens, d, p.String())
			}
		}
		if err != nil {
			// 意外中断（用户停止 / 网络断 / 上游报错）：保住已生成的内容，用 status 标记状态，
			// 不再把“——（中断：…）”塞进正文（说明交给前端按 status 渲染）。
			st := "interrupted"
			if !errors.Is(err, context.Canceled) {
				st = "failed"
			}
			body := strings.TrimSpace(content.String())
			if body != "" || reasoning.Len() > 0 {
				flushPending(st)
				c.Messages = append(c.Messages, store.Message{
					Role: "assistant", Content: body, Reasoning: reasoning.String(), ReasoningMs: reasonMs, Status: st, Seq: pendingSeq,
				})
			}
			if body == "" {
				// 一个字都没出就断了：补一条说明，前端仍能看到“这一轮被中断”
				note := "（已停止）"
				if !errors.Is(err, context.Canceled) {
					note = "（中断：" + err.Error() + "）"
				}
				c.Messages = append(c.Messages, store.Message{Role: "assistant", Content: note, Status: st, Origin: "system"})
			}
			if e := a.st.Save(c); e != nil { // 中断也要留住上下文（用户消息 / 已完成的工具轮次）
				logx.Warn("中断后保存上下文失败 conv=%s: %v", c.ID, e)
			}
			a.flushInterjects(t)
			return err
		}
		if len(calls) == 0 {
			flushPending("done")
			c.Messages = append(c.Messages, store.Message{
				Role: "assistant", Content: strings.TrimSpace(content.String()), Reasoning: reasoning.String(), ReasoningMs: reasonMs,
				Status: "done", Seq: pendingSeq})
			if err := a.st.Save(c); err != nil {
				return err
			}
			a.flushInterjects(t) // 本轮没有工具轮次 → 未消费的插话落库，下轮可见
			return nil
		}
		// 跑飞检测：连续 3 轮调用完全相同的工具与参数 → 视为空转，收尾并说明
		if len(calls) > 0 {
			sig := calls[0].Function.Name + calls[0].Function.Arguments
			if sig == lastSig {
				sameCallStreak++
			} else {
				lastSig, sameCallStreak = sig, 1
			}
			if sameCallStreak >= 3 {
				if pendingSeq != 0 {
					logx.Check("删占位消息", a.st.DeleteMessage(convID64, pendingSeq))
					pendingSeq = 0
				}
				note := "（检测到连续 3 轮调用同一个工具、同样参数，已中止以免空转。可以换个说法让我继续。）"
				c.Messages = append(c.Messages, store.Message{Role: "assistant", Content: note, Origin: "system"})
				logx.Check("空转中止落库", a.st.Save(c))
				if onDelta != nil {
					onDelta(note, "")
				}
				return nil
			}
		}

		// 记录带 tool_calls 的助手消息
		// 工具轮放弃流式占位行（UpdateMessage 不写 tool_calls），改走下面的整体插入
		if pendingSeq != 0 {
			logx.Check("删占位消息", a.st.DeleteMessage(convID64, pendingSeq))
			pendingSeq = 0
		}
		c.Messages = append(c.Messages, store.Message{
			Role: "assistant", Content: strings.TrimSpace(content.String()),
			Reasoning: reasoning.String(), ReasoningMs: reasonMs, ToolCalls: calls})
		// 工具轮：先落库，再执行（中断也不丢）。
		// 写不进去就停 —— 否则这一轮真的会去执行工具，但历史里没有对应的
		// tool_calls，下次读回来上下文是断的。
		if err := a.st.Save(c); err != nil {
			return fmt.Errorf("保存工具调用失败：%w", err)
		}
		// 并行执行
		results := make([]any, len(calls))
		toolMs := make([]int64, len(calls))
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Add(1)
			go func(i int, call llm.ToolCall) {
				defer wg.Done()
				spec, ok := reg[call.Function.Name]
				if !ok {
					results[i] = "✗ 没有这个工具：" + call.Function.Name
					return
				}
				t.toolStart(call.Function.Name, call.Function.Arguments)
				t0 := time.Now()
				var res any
				// 参数不是合法 JSON 时**不要执行**：以前是吞掉解析错误、用空参数把
				// 工具跑一遍，模型看到的结果和它发的参数对不上，还会产生副作用。
				// 现在把解析错误原样作为工具结果交回模型，让它自己改。
				var args map[string]any
				raw := strings.TrimSpace(call.Function.Arguments)
				if raw == "" {
					args = map[string]any{}
				} else if err := json.Unmarshal([]byte(raw), &args); err != nil {
					res = "✗ 参数不是合法 JSON：" + err.Error()
				}
				if res == nil {
					if args == nil {
						args = map[string]any{}
					}
					out, err := spec.Run(ctx, args, &tools.Env{Messages: c.Messages, SpawnTask: t.SpawnTask, FailTask: t.FailTask,
						Memory: a.mem, Wiki: a.wiki, ConvID: convIDOf(c)})
					if err != nil {
						out = "✗ " + err.Error()
					}
					res = out
				}
				ms := time.Since(t0).Milliseconds()
				toolMs[i] = ms
				logx.Info("tool.run name=%s ms=%d", call.Function.Name, ms)
				results[i] = res
				if onTool != nil {
					onTool(call.Function.Name, call.Function.Arguments, res, ms)
				}
			}(i, call)
		}
		wg.Wait()
		for i, call := range calls {
			textOut, imgs := splitResult(results[i])
			c.Messages = append(c.Messages, store.Message{
				Role: "tool", ToolCallID: call.ID, Content: textOut, ToolResult: results[i], Images: imgs, ToolMs: toolMs[i]})
			if len(imgs) > 0 {
				// OpenAI 的 tool 消息不能带图 → 用一条 user 消息把像素喂给模型
				c.Messages = append(c.Messages, store.Message{
					Role: "user", Content: "（上一个工具的截图，请以图为准）", Images: imgs})
			}
		}
		logx.Check("工具结果落库", a.st.Save(c))
	}
	// 轮次用尽：不能静默返回空回复 ✗ —— 补一条说明并落库
	note := fmt.Sprintf("（已达到工具轮次上限 %d 轮，本轮没有给出最终结论。可以追问一句\"继续\"让它接着做，或到设置里调高上限。）", limit)
	c.Messages = append(c.Messages, store.Message{Role: "assistant", Content: note, Origin: "system"})
	if err := a.st.Save(c); err != nil {
		return err
	}
	a.flushInterjects(t)
	if onDelta != nil {
		onDelta(note, "")
	}
	return nil
}

// echoField：上游要求的思考字段名（reasoning_content / reasoning / ""）。
// 空 = 这个上游不吐思考，别回传 —— 严格的兼容实现遇到不认识的字段会 400。
// toWire：store.Message → 发给上游的 wire 消息。
//
// 这里**保留全部图片**，"只留最后一张"由 stripAllButLastImage 对整份 surface
// 统一处理。以前在 toWire 里按传入切片剥图，而缓存只把新消息过一遍 toWire，
// 缓存里的旧图就再也不会被剥 —— 连续带图时 base64 一轮一轮累积。
// 工具结果的发送投影（与入库解耦）。
//
// 库里有全文，发出去只给"头 + 尾 + 一句怎么取回中间"。
// 关键：这段投影**只依赖消息自身内容与 seq**，不依赖它离现在多远——
// 位置相关的裁剪会让同一条消息在不同回合里投影出不同结果，
// 前缀一变，提示词缓存就整段作废（这个坑之前踩过一次）。
const (
	pruneThresholdRunes = 8192
	pruneHeadRunes      = 4096
	pruneTailRunes      = 1024
)

func projectToolResult(seq int, s string) string {
	r := []rune(s)
	if len(r) <= pruneThresholdRunes {
		return s
	}
	return string(r[:pruneHeadRunes]) +
		fmt.Sprintf("\n\n[... 工具输出中间已裁剪（原文 %d 字符）；完整内容在会话记录里，用 recall around=%d 查看 ...]\n\n", len(r), seq) +
		string(r[len(r)-pruneTailRunes:])
}

func toWire(msgs []store.Message, reg map[string]*tools.Spec, echoField string) ([]llm.Message, bool) {
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		var content any = m.Content
		if len(m.Images) > 0 {
			parts := []map[string]any{{"type": "text", "text": m.Content}}
			for _, img := range m.Images {
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]string{"url": inlineImage(img)}})
			}
			content = parts
		}
		if m.Role == "tool" {
			switch c := content.(type) {
			case string:
				content = projectToolResult(m.Seq, c)
			case []map[string]any:
				for _, part := range c {
					if t, ok := part["text"].(string); ok {
						part["text"] = projectToolResult(m.Seq, t)
					}
				}
			}
		}
		w := llm.Message{Role: m.Role, Content: content, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID}
		// 思考回传：DeepSeek 系要求 assistant 历史带上它，否则多轮里模型每轮都在"重新想"
		if echoField != "" && m.Role == "assistant" && strings.TrimSpace(m.Reasoning) != "" {
			if echoField == "reasoning_content" {
				w.ReasoningContent = m.Reasoning
			} else {
				w.Reasoning = m.Reasoning
			}
		}
		out = append(out, w)
	}
	return out, true
}

// countImages：一条 wire 消息里带了几张图。
func countImages(v any) int {
	parts, ok := v.([]map[string]any)
	if !ok {
		return 0
	}
	n := 0
	for _, p := range parts {
		if _, has := p["image_url"]; has {
			n++
		}
	}
	return n
}

// contentText：取多模态 content 里的文字部分（剥图后要留一行说明）。
func contentText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []map[string]any:
		for _, p := range t {
			if s, ok := p["text"].(string); ok {
				return s
			}
		}
	}
	return ""
}

// stripAllButLastImage：对**整份** surface 应用"只保留最后一张图"。
//
// 图片一旦进了请求，之后每一轮都会被重发（历史是完整发出去的）。实测 conv 1469：
// 看了四五次 2.5MB 的截图，上下文累积到 7.28MB。剥掉之后，"看一眼"就真的只是
// 看一眼：下一轮起它是文字，需要再看就再调 view_image。
func stripAllButLastImage(msgs []llm.Message) []llm.Message {
	lastImg := -1
	for i := len(msgs) - 1; i >= 0; i-- {
		if countImages(msgs[i].Content) > 0 {
			lastImg = i
			break
		}
	}
	if lastImg < 0 {
		return msgs
	}
	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		n := countImages(out[i].Content)
		if n == 0 || i == lastImg {
			continue
		}
		// 早前的图：留一行说明，模型想要再看可以重新调 view_image
		out[i].Content = contentText(out[i].Content) +
			"\n（这里原本有 " + fmt.Sprint(n) + " 张图，为节省上下文已省略；需要再看请调 view_image）"
	}
	return out
}

func stringify(v any) string {
	switch t := v.(type) {
	case string:
		return t
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

// compact：上下文压缩（轻量、可预测）。
// 规则：保留 system + 最近 keep 条消息；更早的折叠成一条"省略说明"。
// 不调用模型做摘要（省钱、可预测）；需要更聪明的摘要时再换。

// ---------------------------------------------------------------------------
// surface 缓存
//
// 压缩只影响"发给模型的那一份"（surface），数据库里的历史一条不动。
// 但以前每轮都从完整历史重算：4599 条消息、280 万字符的会话里，
// compact 被触发 1900 多次，每次都在做同一件事，日志也刷屏。
//
// 这里缓存上一次算好的 surface：只要历史是"只追加"（seq 连续），
// 就复用缓存、只把新消息 toWire 后接上去，再决定要不要压。
// 会话被回滚/改写（seq 不连续）或预算变了，自动全量重算。
//
// 对应 DSH 的 surface.replaceGeneration —— 换的是发送视图的版本，不是数据。
// ---------------------------------------------------------------------------

type surfaceCache struct {
	lastSeq int
	budget  int
	// 缓存键：换 profile / 换思考字段 / 摘要更新都要重建。
	// 以前只比 lastSeq 和 budget —— 同一会话中途换 profile（允许）时，
	// 会把旧 reasoning 字段发给新上游；摘要更新后视图也停在旧上下文。
	reasoningField string
	profile        string
	summaryUpto    int
	checkpoint     string        // 摘要正文：同 upto 换了摘要内容时必须重建
	msgs           []llm.Message // 不含 system；已按"只留最后一张图"处理
}

var (
	surfaceMu       sync.Mutex
	surfaceCacheMap = map[string]*surfaceCache{}
)

// liveMessages：还需要发给模型的消息，跳过已被摘要覆盖的前缀。
// 摘要就是那一段的替身；被覆盖的消息再发一遍既浪费 token，又会把前缀撑大。
func liveMessages(c *store.Conversation) []store.Message {
	if c == nil || c.SummaryUpto <= 0 {
		return c.Messages
	}
	n := 0
	for n < len(c.Messages) && c.Messages[n].Seq <= c.SummaryUpto {
		n++
	}
	return c.Messages[n:]
}

// buildSurface：返回本轮要发给模型的消息（不含 system），尽量复用缓存。
func (a *Agent) buildSurface(c *store.Conversation, reg map[string]*tools.Spec, keep int) ([]llm.Message, bool) {
	bd := a.budgetOf(c)
	budget := bd.Threshold // token
	echo := a.llm.ReasoningField()

	// 已被摘要覆盖的历史不再发送：那段的替身就是摘要本身。
	// 以前只把摘要当额外一条消息插进去、历史照发，结果是
	//   1) 摘要花了一次真金白银的调用，token 一点没省；
	//   2) 每轮把前缀撑大，跨回合必然重新 prefill（conv 1500 实测多发了 8 万 token）。
	// SummaryUpto 是"摘要覆盖到第几条"，cut 对齐在 user 上，所以切完仍从 user 开始。
	body := liveMessages(c)

	surfaceMu.Lock()
	cache := surfaceCacheMap[c.ID]
	surfaceMu.Unlock()

	var prev []llm.Message
	start := 0
	if cache != nil && cache.budget == budget && cache.reasoningField == echo &&
		cache.profile == a.profile.Name && cache.summaryUpto == c.SummaryUpto &&
		cache.checkpoint == c.Summary && len(cache.msgs) > 0 {
		for i, m := range body {
			if m.Seq > cache.lastSeq {
				start = i
				break
			}
			start = i + 1
		}
		// 只追加才能复用：上一条正好是缓存记的那条，说明历史没被改写
		if start > 0 && body[start-1].Seq == cache.lastSeq {
			prev = cache.msgs
		} else {
			start = 0
		}
	}

	fresh, _ := toWire(body[start:], reg, echo)
	all := make([]llm.Message, 0, len(prev)+len(fresh))
	all = append(all, prev...)
	all = append(all, fresh...)

	// 对整份 surface 统一剥图（prev + fresh）。只对 fresh 做的话，缓存里的
	// 旧图不会再被剥，连续带图时 base64 会一轮一轮累积。
	all = stripAllButLastImage(all)

	// 不再预先删掉首条压缩说明：compact() 要压缩时会用它替换出新的一条，
	// 不压缩时（总量已回到预算内）原样保留。之前无条件删，再遇到 total<=budget
	// 就直接返回，说明就凭空消失了 —— 模型看到"内容少了一截"却没有 recall 指引。
	preLen := len(all)
	all = compact(all, keep, budget, bd.Ratio)
	compacted := len(all) < preLen

	var lastSeq int
	if len(c.Messages) > 0 {
		lastSeq = c.Messages[len(c.Messages)-1].Seq
	}
	surfaceMu.Lock()
	surfaceCacheMap[c.ID] = &surfaceCache{lastSeq: lastSeq, budget: budget, reasoningField: echo,
		profile: a.profile.Name, summaryUpto: c.SummaryUpto, checkpoint: c.Summary, msgs: all}
	surfaceMu.Unlock()
	return all, compacted
}

func compact(msgs []llm.Message, keep int, budget int, ratio float64) []llm.Message {
	var sys *llm.Message
	start := 0
	if len(msgs) > 0 && msgs[0].Role == "system" {
		sys = &msgs[0]
		start = 1
	}
	body := msgs[start:]
	total := 0
	for _, m := range body {
		t, imgs := costMessage(m, ratio)
		total += t + imgs*imageTokensPerImg
	}
	if keep <= 0 {
		keep = 12
	}
	// 只在"超出预算"时才压缩（对齐 Open WebUI 的按比例保留）：
	// 之前是 len(body) > keep 就砍到 16 条 ✗ 工具轮很快就把最近几步砍掉了 ✓
	if total <= budget {
		return msgs
	}
	// 从最早开始砍，直到剩余内容不超过预算的一半（保留最近一大段上下文）
	cut := 0
	remain := total
	for cut < len(body) && remain > budget/2 {
		t, imgs := costMessage(body[cut], ratio)
		remain -= t + imgs*imageTokensPerImg
		cut++
	}
	// 保留下限：没超预算时以 keep 为目标；超预算时必须能砍到预算内 ✗
	// （之前固定"至少留 keep=16 条"→ 消息数<16 时完全砍不动 → 请求体超上限被拒 ✓ 复现于 conv 22）
	minKeep := keep
	if total > budget && minKeep > 1 {
		// 超预算时至少要能砍到 1 条：之前固定留 4 条，遇到"最后几条里有大图"
		// 就砍不动了（实测：416 条砍到 6 条仍剩 7MB，最后一条是 2.5MB 截图）。
		minKeep = 1
	}
	if max := len(body) - minKeep; cut > max {
		cut = max
	}
	if cut <= 0 {
		return msgs
	}
	// 边界优先落在 user 上：落在 tool 上会把 tool 结果和它的 tool_call 拆开，
	// 落在 assistant 上可能把 tool_calls 和后续 tool 消息拆开。
	// 但如果最近几条里没有 user（连续工具轮），就保持原切点 —— 退到 0 等于完全不压缩。
	origCut := cut
	for cut > 0 && body[cut].Role != "user" {
		cut--
	}
	if cut == 0 && origCut > 0 {
		// 整段里找不到 user 边界：宁可这次不压缩，也不能把 tool_call 和它的结果拆开。
		// 协议被破坏（tool 结果没有对应的 assistant）比"这次没压成"严重得多。
		// 超预算交给兜底闸，它会报出是哪一组工具链太大。
		return msgs
	}
	if cut <= 0 {
		return msgs
	}
	var done []string
	for _, m := range body[:cut] {
		for _, tc := range m.ToolCalls {
			args := strings.ReplaceAll(tc.Function.Arguments, "\n", " ")
			if len(args) > 80 {
				args = args[:80] + "…"
			}
			done = append(done, "- "+tc.Function.Name+" "+args)
		}
	}
	if len(done) > 12 {
		done = done[len(done)-12:]
	}
	noteText := fmt.Sprintf("（上下文压缩：更早的 %d 条消息已省略。", cut)
	if len(done) > 0 {
		noteText += "这些工具调用已经执行过，结果是当时就地看过的，不要重复执行：\n" + strings.Join(done, "\n")
	}
	noteText += "\n这些内容没有丢：它们还在本会话记录里，用 recall <关键词> 就能检索回来" +
		"（一次最多 3 条，命中不够再换关键词，不要反复搜同一件事）。" +
		"找不到再问用户，不要猜。）"
	note := llm.Message{Role: "user", Content: noteText}
	out := make([]llm.Message, 0, keep+2)
	if sys != nil {
		out = append(out, *sys)
	}
	out = append(out, note)
	out = append(out, body[cut:]...)
	// 砍到底仍然超预算（典型：最后几条里有几 MB 的截图）→ 剥图再来一次。
	// 不这么做只能拒绝请求，而她本来也不需要反复看那张图。
	var after int
	for _, m := range out {
		t, imgs := costMessage(m, ratio)
		after += t + imgs*imageTokensPerImg
	}
	if after > budget {
		out = stripImages(out)
	}
	return out
}

// summarizePlan：本轮摘要要覆盖的范围 [start, cut)，以及其中"上次摘要之后
// 新增"的字符数。ok=false 表示没有值得摘要的新内容（没到切点 / 已经摘过这一段 /
// 新增太少）。willSummarize 与 maybeSummarize 共用同一份判断，避免"报压缩中
// 但什么都没做"。
func (a *Agent) summarizePlan(c *store.Conversation, keep int) (start, cut, newChars int, ok bool) {
	cut = len(c.Messages) - keep
	if cut <= 0 {
		return 0, 0, 0, false
	}
	// 切点落在 user 上：否则会把 tool_call 与它的结果拆开
	for cut < len(c.Messages) && c.Messages[cut].Role != "user" {
		cut++
	}
	if cut <= 0 {
		return 0, 0, 0, false
	}
	// SummaryUpto 之前的内容已经进过摘要，不再重复送一遍
	for start < cut && c.Messages[start].Seq <= c.SummaryUpto {
		start++
	}
	if start >= cut {
		return 0, 0, 0, false
	}
	r := a.ratioOf(c)
	for _, m := range c.Messages[start:cut] {
		newChars += costText(m.Content, r)
	}
	// 新增太少就先不摘：摘要模型也是一次真金白银的调用，
	// 每个回合/每个工具轮都拿一点点新内容去重算一次不值得。
	// （SummaryUpto==0 是第一次摘要，不设这个门槛。）
	if c.SummaryUpto > 0 && newChars < a.budgetOf(c).Threshold/8 {
		return 0, 0, 0, false
	}
	return start, cut, newChars, true
}

// willSummarize：本轮是否真的会触发摘要压缩（与 maybeSummarize 同一份判断），
// 用来决定要不要给前端发 compacting 阶段。
func (a *Agent) willSummarize(c *store.Conversation, sys string, specs any) bool {
	if a.pressureOfConv(c, sys, specs).Total < a.budgetOf(c).Threshold {
		return false
	}
	keep := a.profile.KeepMessages
	if keep <= 0 {
		keep = a.cfg.KeepMessages
	}
	_, _, _, ok := a.summarizePlan(c, keep)
	return ok
}

// 摘要的两种 prompt：新建检查点 / 与已有检查点合并。
//
// 结构照搬 DSH（MIT）的 8 段模板——它不是"摘要要写得好"，而是**规定什么必须活下来**：
// 路径、命令、报错原文、数值、用户原话，这些都是无法重新推导的东西。
// 中文场景额外加一条：叙述用中文，精确串逐字保留原文，不许翻译。
const summaryPrompt = `你是压缩引擎。把下面的对话压成一份结构化检查点，让另一个模型能接着干活、不必回头重读。

严格按下面的 Markdown 结构输出，每一节都必须保留；没有内容就写 (none)，不许删节：

## 原始需求与目标
## 关键技术概念
## 文件与代码
## 错误与修复
## 待办
## 当前工作
## 下一步
## 关键上下文

规则：
- 叙述用中文；文件路径、命令、报错原文、标识符、数值、函数签名**逐字保留原文**，不要翻译、不要改写。
- 用户的原话与纠正要如实引用，不要转述成你自己的话。
- 不确定的写"不确定"，不要编造。
- 不要提"这是摘要"或"上下文被压缩"。`

const summaryMergePrompt = `你是压缩引擎。下面是已有的检查点和需要并入的新对话。请合并成一份**新的**结构化检查点：
仍然是那 8 节的结构，保留仍然成立的事实，丢掉已经过时的，把新信息合并进去，不要简单叠加。

## 原始需求与目标
## 关键技术概念
## 文件与代码
## 错误与修复
## 待办
## 当前工作
## 下一步
## 关键上下文

规则：
- 叙述用中文；文件路径、命令、报错原文、标识符、数值、函数签名**逐字保留原文**，不要翻译、不要改写。
- 用户的原话与纠正要如实引用。
- 不确定的写"不确定"，不要编造。
- 不要提"这是摘要"或"上下文被压缩"。`

// maybeSummarize：超过预算时，把"最近 keep 条之前"的消息交给摘要模型，
// 生成检查点（summary + upto + model + ts）。失败不阻断本轮（降级为轻量裁剪）。
func (a *Agent) maybeSummarize(ctx context.Context, c *store.Conversation, keep int, sys string, specs any) error {
	// 触发条件与裁剪、界面、兜底闸共用同一个 pressure（见 budget.go）。
	// 注意：这里用的是 liveMessages，摘要覆盖过的部分不算——之前 willSummarize
	// 排除了、这里没排除，两个函数对同一件事给出了不同答案。
	if a.pressureOfConv(c, sys, specs).Total < a.budgetOf(c).Threshold {
		return nil
	}
	start, cut, _, ok := a.summarizePlan(c, keep)
	if !ok {
		return nil
	}
	// 摘要输入：按角色分配取样额度，并设总上限。
	// 原来每条只给末尾 400 字——一条 7000 字的工具输出只贡献最后 400 字，
	// 而"最后 400 字"往往是日志尾巴，未必有信息。用户原话必须尽量全留。
	const (
		sumUserChars  = 4000   // 用户原话（含纠正）最重要
		sumAsstChars  = 1500   // 助手正文：结论与决策
		sumToolChars  = 1200   // 工具输出：多半是日志，头尾各取一半
		sumInputChars = 120000 // 总输入上限（约 60K token，r≈2）
		sumOutChars   = 6000   // 摘要目标长度（≈3K token）
	)

	var b strings.Builder
	if c.Summary != "" {
		// 只把上次检查点之后的新增部分交给模型，旧的作为起点带上，
		// 免得每次都把整段历史重发一遍。
		b.WriteString("[已有检查点]\n")
		b.WriteString(c.Summary)
		b.WriteString("\n\n[新增对话]\n")
	}
	type piece struct {
		role string
		text string
	}
	var pieces []piece
	for _, m := range c.Messages[start:cut] {
		cap := sumAsstChars
		switch m.Role {
		case "user":
			cap = sumUserChars
		case "tool":
			cap = sumToolChars
		}
		pieces = append(pieces, piece{m.Role, headTailRunes(m.Content, cap)})
	}
	total := 0
	for _, p := range pieces {
		total += len([]rune(p.text))
	}
	// 超总量就丢最早的：越近的内容越决定"当前在做什么"
	drop := 0
	for total > sumInputChars && drop < len(pieces)-4 {
		total -= len([]rune(pieces[drop].text))
		drop++
	}
	if drop > 0 {
		b.WriteString(fmt.Sprintf("（更早的 %d 条已省略）\n", drop))
	}
	for _, p := range pieces[drop:] {
		b.WriteString(p.role)
		b.WriteString(": ")
		b.WriteString(p.text)
		b.WriteString("\n")
	}

	prompt := summaryPrompt
	if c.Summary != "" {
		prompt = summaryMergePrompt
	}
	prompt += "\n\n" + b.String()

	// 摘要模型：profile.Summarizer 指定，否则用自己
	sumProfile := a.profile
	if a.profile.Summarizer != "" {
		if p, ok := config.GetProfile(a.profile.Summarizer); ok {
			sumProfile = p
		}
	}
	sr := sumProfile.Resolve()
	sumBase, sumKey := sr.BaseURL, sr.APIKey
	if sumKey == "" {
		sumKey = a.cfg.APIKey
	}
	if sumBase == "" {
		sumBase = a.cfg.BaseURL
	}
	sc := llm.New(sumBase, sumKey)
	out, err := sc.Chat(ctx, llm.ChatRequest{Model: sr.ModelID, ReasoningEffort: sumProfile.ReasoningEffort,
		MaxTokens: 3000, // 目标约 6000 字符；给足但别让它写成一篇小说
		Messages:  []llm.Message{{Role: "user", Content: prompt}}})
	if err != nil || strings.TrimSpace(out) == "" {
		return err
	}
	// 先落库，成功了才改内存。
	// 反过来（先改内存再 Save）一旦写失败，liveMessages 已经按新检查点隐藏了旧历史，
	// 但这轮结束时库里并没有它——本轮看到的历史和下一轮不一致。
	summary := strings.TrimSpace(out)
	upto := c.Messages[cut-1].Seq
	at := time.Now()
	if err := a.st.SaveSummary(c.ID, summary, upto, sr.ModelID, at); err != nil {
		return err // 内存保持旧状态，下一轮会重试
	}
	c.Summary = summary
	c.SummaryUpto = upto
	c.SummaryModel = sr.ModelID
	c.SummaryAt = at
	// 摘要元数据就在 SummaryModel / SummaryAt 里，不再往 KV 写一份
	return nil
}

func tailRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// splitResult：工具结果是 []map{type:text|image} 时拆成 文本 + 图片列表。
func splitResult(v any) (string, []string) {
	parts, ok := v.([]map[string]any)
	if !ok {
		return stringify(v), nil
	}
	var text string
	var imgs []string
	for _, p := range parts {
		switch p["type"] {
		case "text":
			if t, ok := p["text"].(string); ok {
				text += t
			}
		case "image":
			if u, ok := p["url"].(string); ok {
				imgs = append(imgs, u)
			}
		}
	}
	if text == "" {
		text = "（工具返回了一张图片）"
	}
	return text, imgs
}

// wireLen：Content 可能是 string 或 []parts，估算字符数即可（只用于预算判断）。
// 统一按"字符(rune)"计数：中文 1 字 = 1，不再用字节数
// （之前 len(string) 是字节数，中文会被放大 ~3 倍，导致 token 估算虚高、raw 与 chars 不可比）
// guardSystem：system 提示的总量保险。
//
// 各段都有自己的预算：人格是手写的、记忆按窗口比例、KV 有队列上限、摘要有压缩。
// 全都生效时总和不可能到窗口的 15% —— 到了就说明某处预算失效（bug）。
// 所以这里**不裁剪**：打 ERROR 日志，并在提示里写明，让 bug 暴露出来而不是被静默掩盖。
func (a *Agent) guardSystem(sys string) string {
	win := a.profile.ContextWindow
	if win <= 0 || sys == "" {
		return sys
	}
	limit := win * 15 / 100
	if n := utf8.RuneCountInString(sys); n > limit {
		logx.Error("system 提示超预算：%d 字 > %d（窗口 %d）—— 某处预算没生效，这是 bug", n, limit, win)
		sys += fmt.Sprintf("\n\n[系统警告] system 提示 %d 字，超过窗口 15%% 的预算（%d）。"+
			"这不是正常情况，请把这条反馈给开发者。", n, limit)
	}
	return sys
}

func wireLen(v any) int {
	switch t := v.(type) {
	case string:
		return utf8.RuneCountInString(t)
	case []map[string]any:
		n := 0
		for _, p := range t {
			if s, ok := p["text"].(string); ok {
				n += utf8.RuneCountInString(s)
			}
			// 图片按**固定档位**计入，不按 base64 长度。
			//
			// API 的图片计费是按分辨率算的固定值（约 1000 token/张），
			// 和字节数无关；DSH 也是只算引用结构、不算 base64
			// （dsh-token-meter 里 image 分支只 JSON.stringify(reference)）。
			//
			// 按字节算会高估 155 倍：一张 150KB 截图 → base64 280KB → 算成 15.5 万"字符"，
			// 而实际只值 1000 token ≈ 4000 字符当量。后果是压缩逻辑以为
			// "一张图撑爆预算"，把几百条历史全砍掉，模型失忆后重读源码——
			// 长任务里工具调用暴涨就是这么来的。
			if iu, ok := p["image_url"].(map[string]string); ok && iu["url"] != "" {
				n += int(float64(imageTokenCost) * fallbackCharsPerToken)
			}
		}
		return n
	}
	return 0
}

// inlineImage：把 /shots/… 读成 data URL；本来就是 data: 的原样返回
func inlineImage(img string) string {
	if strings.HasPrefix(img, "data:") || img == "" {
		return img
	}
	if strings.HasPrefix(img, "/shots/") {
		b, err := os.ReadFile(config.DataPath(img))
		if err != nil {
			return ""
		}
		mime := "image/png"
		if strings.HasSuffix(strings.ToLower(img), ".jpg") || strings.HasSuffix(strings.ToLower(img), ".jpeg") {
			mime = "image/jpeg"
		}
		return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
	}
	return img
}

// Measure 按"即将发送的形态"返回压力分项与预算（token）。
//
// 这是界面百分比、日志、兜底闸、摘要触发共用的唯一口径（budget.go）。
// 与真正发送的差别只有时钟注入：它有 10 分钟限流、且调用会消费限流，
// 这里不调用（一条时钟约几十 token，不影响判断）。
func (a *Agent) Measure(c *store.Conversation) (Pressure, Budget) {
	reg := tools.ForProfile(tools.Registry(), a.profile)
	keep := a.profile.KeepMessages
	if keep <= 0 {
		keep = a.cfg.KeepMessages
	}
	bd := a.budgetOf(c)
	msgs, _ := toWire(liveMessages(c), reg, a.llm.ReasoningField())
	msgs = stripAllButLastImage(msgs) // 与实际发送视图一致：只留最后一张图
	msgs = compact(msgs, keep, bd.Threshold, bd.Ratio)
	memText := ""
	if a.mem != nil {
		memText = a.mem.Render(memory.BudgetFor(a.profile.ContextWindow))
	}
	sys := ""
	if a.cfg.System != "" || a.profile.System != "" || c.Summary != "" || memText != "" {
		sys = a.buildSystem(c, memText)
		wire := make([]llm.Message, 0, len(msgs)+2)
		wire = append(wire, llm.Message{Role: "system", Content: sys})
		if c.Summary != "" {
			wire = append(wire, llm.Message{Role: "user", Content: "[更早对话的摘要]\n" + c.Summary})
		}
		wire = append(wire, msgs...)
		msgs = wire
	}
	p := a.pressureOfWire(msgs, tools.SchemaJSON(reg), bd.Ratio)
	splitSystemCheckpoint(&p, sys, c.Summary, bd.Ratio)
	return p, bd
}

// convIDOf：会话 id 转 int64（工具要用它绑钩子）
func convIDOf(c *store.Conversation) int64 {
	n, _ := strconv.ParseInt(c.ID, 10, 64)
	return n
}

// clockInjectAt：每个会话上次注入时间感的时间。
// 进程级（不是每次请求新建 Agent 的字段），所以放包级；多实例只有 CLI 一个进程，够用。
// 限流的意义：注入是"临时消息"，不落库，但每条都占几十 token；
// 每轮一条没必要，10 分钟一条足够让模型知道"过了多久"。
const clockInjectInterval = 10 * time.Minute

var (
	clockMu sync.Mutex
	clockAt = map[string]time.Time{}
)

// injectClock 返回要追加到请求末尾的时间消息；不到间隔就返回 nil。
//
// 为什么放尾部而不是系统提示：KV 缓存按**前缀**匹配，系统提示在最前面，
// 里面只要有一个字变了，后面全部作废。实测 14 万 token 的会话因此每轮
// 重读 75 秒（0 reused）。放最后则前面的历史全部命中，只重算这几十 token。
//
// 不落库：它是"发给模型看的此刻快照"，不是对话内容。落库会让历史膨胀，
// 也会让前端多出一些不像人说的话（DSH 把它标成 snapshot 也是同样的考虑）。
func (a *Agent) injectClock(c *store.Conversation) *llm.Message {
	now := time.Now()
	clockMu.Lock()
	last, seen := clockAt[c.ID]
	if seen && now.Sub(last) < clockInjectInterval {
		clockMu.Unlock()
		return nil
	}
	clockAt[c.ID] = now
	clockMu.Unlock()
	logx.Info("clock.inject conv=%s（尾部临时消息，不落库）", c.ID)

	text := a.clockText(c)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return &llm.Message{Role: "user", Content: text}
}

// clockText：给她"时间感"（现在几点、今天在干嘛、上次聊完多久）。// clockText：给她"时间感"（现在几点、今天在干嘛、上次聊完多久）。
// 读不到观察库就只给时间 —— 至少别让她不知道现在几点。
func (a *Agent) clockText(c *store.Conversation) string {
	now := time.Now()
	var events []watch.Event
	if watch.Default != nil {
		var err error
		events, err = watch.Default.Recent(24 * time.Hour)
		logx.Check("读观察事件", err)
	}
	return clock.Render(now, events, lastUserAt(c))
}

// lastUserAt：本会话最后一条用户消息的时间（零值 = 还没有对话）
func lastUserAt(c *store.Conversation) time.Time {
	for i := len(c.Messages) - 1; i >= 0; i-- {
		if c.Messages[i].Role == "user" && !c.Messages[i].CreatedAt.IsZero() {
			return c.Messages[i].CreatedAt
		}
	}
	return time.Time{}
}

// todoText：未完成的待办（最多 20 条）。她要知道"该提醒什么"，
// 否则所谓提醒就只是随口一说。
func (a *Agent) todoText() string {
	return todo.Open(config.DataPath("todos.json")).Render(time.Now(), 20)
}

// journalHint：只给路径，不塞内容（塞进去会吃掉记忆预算，而且日记会越来越长）
func (a *Agent) journalHint() string {
	return (&journal.Store{Dir: config.DataPath("journal")}).Hint()
}

// stripImages：把所有多模态 content 里的 image_url 换成文字占位。
// compact 砍到底仍超预算时用 —— 图片是唯一能让"几条消息 = 几 MB"的东西，
// 与其拒绝请求，不如让她看不见那张图（她本来也不会反复看）。
func stripImages(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	for i := range out {
		parts, ok := out[i].Content.([]map[string]any)
		if !ok {
			continue
		}
		kept := make([]map[string]any, 0, len(parts))
		for _, p := range parts {
			if _, has := p["image_url"]; has {
				kept = append(kept, map[string]any{"type": "text", "text": "（这里原本有一张图，为节省上下文已省略）"})
				continue
			}
			kept = append(kept, p)
		}
		out[i].Content = kept
	}
	return out
}
