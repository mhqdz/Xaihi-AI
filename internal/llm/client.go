// Package llm：OpenAI 兼容客户端，只实现本机用得到的部分（流式 + 非流式）。
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"
)

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolCall struct {
	Index    int          `json:"index,omitempty"`
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type Message struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// 思考回传：DeepSeek 系要求 assistant 历史带上 reasoning_content
	// （opencode 的 deepseek-v4.1-flash 定义里写着 requiresReasoningContentOnAssistantMessages）。
	// 两个字段都留着，但**只会填一个** —— 用上游实际吐出来的那个名字，
	// 由 Client.reasoningField 记着，见 LearnReasoningField。
	ReasoningContent string `json:"reasoning_content,omitempty"`
	Reasoning        string `json:"reasoning,omitempty"`
}

type ChatRequest struct {
	Model           string    `json:"model"`
	Messages        []Message `json:"messages"`
	MaxTokens       int       `json:"max_tokens,omitempty"`
	Temperature     *float64  `json:"temperature,omitempty"`
	Stream          bool      `json:"stream"`
	Tools           any       `json:"tools,omitempty"`
	ReasoningEffort string    `json:"reasoning_effort,omitempty"`
	// Strata 扩展：本轮思考的 token 预算（0=引擎默认，即不设上限）
	ReasoningBudget int `json:"reasoning_budget_tokens,omitempty"`
	// SessionID：这次请求属于哪个会话（配合 Client.SessionHeader 发头）。
	// 放在请求里而不是 Client 上 —— Client 按 profile 共享，两个会话并发时
	// 会互相覆盖，甚至把 A 的 id 发给 B 的请求。
	SessionID string `json:"-"`
}

type Chunk struct {
	Delta     string // 正文增量
	Reasoning string // 思考增量（Strata 的 reasoning_content / 9B 若开思考也有）
	Done      bool
}

// Stats：上游给的用量与速度（OpenAI usage / llama.cpp timings，有就用）
type Stats struct {
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int
	PredictedPerSec  float64
}

// UserAgent：标识自己（opencode 之类的网关明确要求"别用通用 SDK 名"）。
// main 启动时设成 xaihi/<版本>；测试里保持 dev。
var UserAgent = "xaihi/dev"

// OnRequest：每发出一次请求回调一次（body 字节数）。
// 用来发现"请求体异常大"——走代理/境外接口时，大 body 是连接被掐的常见原因。
var OnRequest func(bodyBytes int)

type Client struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
	// SessionHeader：有些网关（比如 OpenCode Go）要求每个对话带一个稳定的
	// 会话 id 做路由与缓存（头名如 x-opencode-session）。头名由 profile 定，
	// 头的**值**由每次请求的 ChatRequest.SessionID 给（见那里的注释）。
	// SessionHeader 为空就不发 —— 普通上游不受影响。
	SessionHeader string
	// Headers：额外固定头（由 profile 配），内置头优先，覆盖不了
	Headers map[string]string
	// reasoningField：上游实际用的思考字段名（reasoning_content / reasoning）。
	// **自适应，不靠配置**：第一次收到哪种就用哪种回传。没收到过就不回传 ——
	// 严格的兼容实现遇到不认识的字段会 400，不能对没吐过思考的上游硬塞。
	reasoningField string

	mu sync.Mutex
}

// learnFromDelta：从一次增量里学"上游用哪个思考字段"
func (c *Client) learnFromDelta(rc, r string) {
	if rc != "" {
		c.LearnReasoningField("reasoning_content")
	} else if r != "" {
		c.LearnReasoningField("reasoning")
	}
}

// LearnReasoningField：记下上游用的思考字段名（只记第一次，之后不改）
func (c *Client) LearnReasoningField(field string) {
	if field == "" {
		return
	}
	c.mu.Lock()
	if c.reasoningField == "" {
		c.reasoningField = field
	}
	c.mu.Unlock()
}

// ReasoningField：回传时该用哪个字段；空 = 这个上游不吐思考，别回传
func (c *Client) ReasoningField() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reasoningField
}

func New(baseURL, apiKey string) *Client {
	return &Client{BaseURL: baseURL, APIKey: apiKey, HTTP: &http.Client{Timeout: 0,
		// Proxy 必须显式给：零值 Transport 的 Proxy 是 nil，等于「永不代理」。
		// 走境外接口（opencode 之类）时直连会走 IPv6，经常被 reset by peer。
		Transport: &http.Transport{
			Proxy:              http.ProxyFromEnvironment,
			DisableKeepAlives:  true,
			DisableCompression: true,
			// 强制 IPv4：这台机器到 Cloudflare 的 IPv6 是坏的（`connection reset by peer`
			// 全是 v6 地址）。Go 默认 happy-eyeballs 会先连上更快的 v6，然后被 reset。
			// DSH 那边也是直连、没配代理，说明 v4 直连是通的。
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
				return d.DialContext(ctx, "tcp4", addr)
			},
		}}}
}

// post 带重试：**只重试"还没开始读流"的失败**。
//
// 走代理/境外接口时，`read: connection reset by peer` 和裸 `EOF` 很常见 ——
// 连接建好了，但等响应头的时候对端把它掐了。这种失败重试是安全的：
// 请求体还没被消费成一次推理，重发不会产生两次副作用。
// 一旦开始读流就不再重试（那可能已经吐了一半内容，重来会让消息重复）。
func (c *Client) post(ctx context.Context, body any, sessionID string) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	if OnRequest != nil {
		OnRequest(len(b))
	}
	url := strings.TrimRight(c.BaseURL, "/") + "/chat/completions"
	// 与 DSH 的 pi-ai 对齐：5 次、退避 0.5s 起指数到 8s、±25% 抖动。
	// 它那边的"500ms 重连"其实就是第一次退避，不是超时。
	const maxAttempts = 5
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(retryDelay(attempt - 1)):
			}
		}
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		req.Close = true // 每个请求独立连接：本机 python 代理不支持长连接复用
		// 自定义头先设，内置的（Content-Type/UA/会话/授权）后设 —— 用户配的头
		// 不能覆盖这几个，否则一个手滑就把认证弄坏了
		for k, v := range c.Headers {
			req.Header.Set(k, v)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", UserAgent)
		if c.SessionHeader != "" && sessionID != "" {
			req.Header.Set(c.SessionHeader, sessionID)
		}
		if c.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+c.APIKey)
		}
		resp, err := c.HTTP.Do(req)
		if err == nil {
			// 5xx 也算"还没开始读流"，交给上层判断前先重试
			if resp.StatusCode >= 500 && resp.StatusCode <= 504 && attempt < maxAttempts-1 {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
				resp.Body.Close()
				lastErr = fmt.Errorf("upstream %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
				continue
			}
			return resp, nil
		}
		lastErr = err
		if !retryableNetErr(err) || ctx.Err() != nil {
			return nil, err
		}
	}
	return nil, lastErr
}

// retryDelay：0.5s、1s、2s、4s（上限 8s），带 ±25% 抖动。
// 抖动是为了别和别的客户端同时重连。
func retryDelay(i int) time.Duration {
	d := 500 * time.Millisecond
	for j := 0; j < i && d < 8*time.Second; j++ {
		d *= 2
	}
	if d > 8*time.Second {
		d = 8 * time.Second
	}
	f := 0.75 + rand.Float64()*0.5
	return time.Duration(float64(d) * f)
}

// retryableNetErr：只认"连接层面被掐断"这一类，业务错误（4xx）不重试。
func retryableNetErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "connection reset") || strings.Contains(msg, "EOF") ||
		strings.Contains(msg, "broken pipe")
}

// usageLike / timingsLike：兼容两种上游字段
type usageLike struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

type timingsLike struct {
	PredictedN      int     `json:"predicted_n"`
	PredictedPerSec float64 `json:"predicted_per_second"`
	PromptN         int     `json:"prompt_n"`
}

// applyStats：把一次上报合并进本次请求的 Stats。
//
// 用量统计属于**这一次请求**，不能存在共享 Client 上（同 profile 的两个会话
// 并发时会互相覆盖）。同一个请求内以最后一次上报为准：上游给了 usage 就整体
// 覆盖（包括把 cached 归零），不能"只覆盖非零"——那样 cached 从非零变零时会
// 一直保留旧值。
func applyStats(dst *Stats, u *usageLike, t *timingsLike) {
	if u != nil {
		dst.PromptTokens = u.PromptTokens
		dst.CompletionTokens = u.CompletionTokens
		dst.CachedTokens = 0
		if u.PromptTokensDetails != nil {
			dst.CachedTokens = u.PromptTokensDetails.CachedTokens
		}
	}
	if t != nil {
		dst.PredictedPerSec = t.PredictedPerSec
		if dst.CompletionTokens == 0 && t.PredictedN > 0 {
			dst.CompletionTokens = t.PredictedN
		}
	}
}

// Stream 逐块返回增量；onChunk 返回错误即中止。返回本次请求的用量/速度。
func (c *Client) Stream(ctx context.Context, req ChatRequest, onChunk func(Chunk) error) (Stats, error) {
	var stats Stats
	req.Stream = true
	resp, err := c.post(ctx, req, req.SessionID)
	if err != nil {
		return stats, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		return stats, fmt.Errorf("upstream %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			return stats, onChunk(Chunk{Done: true})
		}
		var ev struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage   *usageLike   `json:"usage"`
			Timings *timingsLike `json:"timings"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue // 容忍非标准块
		}
		applyStats(&stats, ev.Usage, ev.Timings)
		for _, ch := range ev.Choices {
			d := ch.Delta
			reasoning := d.ReasoningContent
			if reasoning == "" {
				reasoning = d.Reasoning
			}
			c.learnFromDelta(d.ReasoningContent, d.Reasoning)
			if d.Content != "" || reasoning != "" {
				if err := onChunk(Chunk{Delta: d.Content, Reasoning: reasoning}); err != nil {
					return stats, err
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return stats, err
	}
	// 没见到 [DONE] 就 EOF：上游发了一半就断了。以前干净 EOF 返回 nil，
	// 上层会把这一轮当成正常完成（消息只写了一半却标 done）。
	return stats, io.ErrUnexpectedEOF
}

// Chat 非流式（P0 的 REPL 也用流式，这个留给测试和工具阶段）。
func (c *Client) Chat(ctx context.Context, req ChatRequest) (string, error) {
	req.Stream = false
	resp, err := c.post(ctx, req, req.SessionID)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		return "", fmt.Errorf("upstream %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("empty choices")
	}
	return out.Choices[0].Message.Content, nil
}

var _ = time.Second

// StreamWithTools：带工具的流式请求；tool_calls 按 index 累积分片后返回。
// 同时返回本次请求的用量/速度（不放在共享 Client 上，避免并发串台）。
func (c *Client) StreamWithTools(ctx context.Context, req ChatRequest, onChunk func(Chunk) error, calls *[]ToolCall) (Stats, error) {
	var stats Stats
	req.Stream = true
	resp, err := c.post(ctx, req, req.SessionID)
	if err != nil {
		return stats, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		return stats, fmt.Errorf("upstream %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	acc := map[int]*ToolCall{}
	done := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			done = true
			break
		}
		var ev struct {
			Usage   *usageLike   `json:"usage"`
			Timings *timingsLike `json:"timings"`
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		applyStats(&stats, ev.Usage, ev.Timings)
		for _, ch := range ev.Choices {
			d := ch.Delta
			r := d.ReasoningContent
			if r == "" {
				r = d.Reasoning
			}
			c.learnFromDelta(d.ReasoningContent, d.Reasoning)
			if d.Content != "" || r != "" {
				if onChunk != nil {
					if err := onChunk(Chunk{Delta: d.Content, Reasoning: r}); err != nil {
						return stats, err
					}
				}
			}
			for _, tc := range d.ToolCalls {
				k := tc.Index
				cur, ok := acc[k]
				if !ok {
					cur = &ToolCall{Index: k}
					acc[k] = cur
				}
				if tc.ID != "" {
					cur.ID = tc.ID
				}
				cur.Type = "function"
				if tc.Function.Name != "" {
					cur.Function.Name += tc.Function.Name
				}
				cur.Function.Arguments += tc.Function.Arguments
			}
		}
	}
	for i := 0; i < len(acc); i++ {
		if c, ok := acc[i]; ok {
			*calls = append(*calls, *c)
		}
	}
	if err := sc.Err(); err != nil {
		return stats, err
	}
	if !done {
		// 没见到 [DONE] 就 EOF：上游发了一半就断了，交给上层标 interrupted
		return stats, io.ErrUnexpectedEOF
	}
	return stats, nil
}
