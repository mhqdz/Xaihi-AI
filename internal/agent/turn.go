package agent

import (
	"xaihi/internal/llm"
	"xaihi/internal/store"
)

// Turn：一次请求（一个回合）的全部可变状态。
//
// 为什么要单独一个类型：Agent 是"配置 + 依赖"，是**不可变**的，
// 同一个 profile 的 Agent 可以被多个请求并发使用。以前把这些字段放在
// Agent 上，于是两个并发请求会互相覆盖回调、把 MaxRounds 改来改去
// （`ag := s.a; ag.OnStats = ...` 那种写法），而 `s.a` 还是进程级共享的。
//
// 约定：
//   - 这里的东西**只属于这一轮**，不跨请求复用；
//   - 回调都可以为 nil（CLI、hook、handoff 各自只关心一部分事件）；
//   - 用下面的小写方法访问回调，省掉一堆 `if x != nil`。
type Turn struct {
	Conv *store.Conversation

	// MaxRounds：本回合最多几个工具轮；0 = 不限制（内部硬上限兜底）
	MaxRounds int
	// MsgOrigin：本轮用户消息的来源（user/timer/handoff），落库用
	MsgOrigin string
	// Effort：本轮的思考强度覆盖（空 = 用 profile 默认）。
	// 放这里而不是改 profile，是为了让按 profile 缓存的 Agent 不被"临时改强度"打散。
	Effort string

	// Drain：取出本轮期间用户插话；OnInterject：把插话回显给前端
	Drain       func() []string
	OnInterject func(string)

	OnStats     func(llm.Stats)         // 每轮结束后的上游速度/用量
	OnToolStart func(name, args string) // 工具开始执行（前端显示"执行中"）
	OnStage     func(stage string)      // 阶段性状态（compacting / generating）
	OnSeq       func(seq int)           // 流式消息预分配到的 seq

	// 交接：父会话派发任务 / 子会话汇报失败
	SpawnTask func(kind string, card map[string]any) (int64, error)
	FailTask  func(reason, evidence string) (string, error)
}

// NewTurn：常规回合，来源默认 user
func NewTurn(c *store.Conversation) *Turn {
	return &Turn{Conv: c, MsgOrigin: "user"}
}

func (t *Turn) stage(s string) {
	if t != nil && t.OnStage != nil {
		t.OnStage(s)
	}
}

func (t *Turn) seq(n int) {
	if t != nil && t.OnSeq != nil {
		t.OnSeq(n)
	}
}

func (t *Turn) stats(st llm.Stats) {
	if t != nil && t.OnStats != nil {
		t.OnStats(st)
	}
}

func (t *Turn) toolStart(name, args string) {
	if t != nil && t.OnToolStart != nil {
		t.OnToolStart(name, args)
	}
}

func (t *Turn) interject(text string) {
	if t != nil && t.OnInterject != nil {
		t.OnInterject(text)
	}
}

// drainInterjects：取走本轮待插入的用户插话（没有回调时返回 nil）
func (t *Turn) drainInterjects() []string {
	if t == nil || t.Drain == nil {
		return nil
	}
	return t.Drain()
}

// maxRounds：0 表示不限制，用平台上限兜底
func (t *Turn) maxRounds() int {
	if t == nil || t.MaxRounds <= 0 {
		return int(^uint(0) >> 1)
	}
	return t.MaxRounds
}

// effort：本轮覆盖优先，否则用 profile 的默认
func (t *Turn) effort(def string) string {
	if t == nil || t.Effort == "" {
		return def
	}
	return t.Effort
}

func (t *Turn) origin() string {
	if t == nil || t.MsgOrigin == "" {
		return "user"
	}
	return t.MsgOrigin
}
