// Package store：P0 用 JSON 文件存会话（接口留好，P1 可换 sqlite）。
package store

import (
	"encoding/json"
	"fmt"

	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"xaihi/internal/llm"
)

type Message struct {
	Seq         int            `json:"seq"`
	Role        string         `json:"role"`
	Content     string         `json:"content"`
	Reasoning   string         `json:"reasoning,omitempty"`
	ReasoningMs int64          `json:"reasoning_ms,omitempty"`
	ToolCalls   []llm.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID  string         `json:"tool_call_id,omitempty"`
	ToolResult  any            `json:"tool_result,omitempty"`
	Images      []string       `json:"images,omitempty"` // data:image/...;base64（工具返回的图 ✓）
	CreatedAt   time.Time      `json:"created_at"`
	Origin      string         `json:"origin,omitempty"`  // user | system | timer | handoff
	ToolMs      int64          `json:"tool_ms,omitempty"` // 工具执行耗时（tool 消息用）
	// 消息状态：running | done | interrupted | failed；空串 = 历史数据（按 done 处理）
	Status string `json:"status,omitempty"`
	// 派生字段（不落库）：sysnote | ""，由 web 层读出时计算，前端不再靠正则猜
	Kind string `json:"kind,omitempty"`
}

type Conversation struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Messages  []Message `json:"messages"`
	MsgCount  int       `json:"-"`                   // 列表用的消息条数（不加载消息）
	ParentID  int64     `json:"parent_id,omitempty"` // 0 = 顶层
	Kind      string    `json:"kind,omitempty"`      // chat | child

	// 压缩检查点（模型可换、可追溯）
	Summary      string    `json:"summary,omitempty"`
	SummaryUpto  int       `json:"summary_upto,omitempty"` // 压到第几条 Seq
	SummaryModel string    `json:"summary_model,omitempty"`
	SummaryAt    time.Time `json:"summary_at,omitempty"`
	// KV：会话级元数据（handoff 子会话用它记 profile 名）。
	// **不注入 system prompt** —— 之前那段 `[已知事实]` 已经删了：
	// 它设计成"已知事实"，但没有写入方，实际永远为空。
	KV map[string]string `json:"kv,omitempty"`
	// Profile：当前生成配置；Persona：创建时固化的记忆/wiki 归属，二者不能混用。
	Profile string `json:"profile,omitempty"`
	Persona string `json:"persona,omitempty"`

	// CharsPerToken：本会话实测的"字符 / token"比例（上游 usage.prompt_tokens 折算）。
	// 0 = 还没测过。中文和代码差了 2~3 倍，写死一个常数要么提前砍一半历史、
	// 要么把窗口算大导致压缩永不触发（2026-12-09 实测：中文会话真实 2.31，代码里写的 4）。
	CharsPerToken float64 `json:"chars_per_token,omitempty"`
}

type Store interface {
	Get(id string) (*Conversation, error)
	Save(c *Conversation) error
	List() ([]*Conversation, error)
	ListArchived() ([]*Conversation, error)
	Archive(id string) error
	ArchiveInactiveBefore(t time.Time) (int, error)
	Restore(id string) error
	Delete(id string, hard bool) error
	NextID() string
	// FirstAt：库里最早一条消息的时间（前端算活跃天数）；没有数据时返回零值
	FirstAt() (time.Time, error)

	// 流式预分配：先占一行（status=running），之后按 seq 回填内容。
	// 不支持增量的实现（JSONStore）可以返回错误，调用方会退回“结束时一次性 Save”。
	// SaveSummary：原子写入摘要检查点（只更新摘要相关列）。
	//
	// 为什么要单独一个方法：原来 maybeSummarize 是"先改内存里 c 的
	// Summary/SummaryUpto，最后再 Save(c)"，Save 失败时内存里已经有了新检查点，
	// liveMessages 会立刻隐藏旧历史，而库里没有——本轮与下一轮看到的历史不一致。
	// 用定点 UPDATE 之后，调用方可以先落库、成功了再改内存。
	SaveSummary(id string, summary string, upto int, model string, at time.Time) error

	InsertPending(convID int64, role string) (int, error)
	UpdateMessage(convID int64, seq int, content, reasoning string, reasoningMs int64, status string) error
	DeleteMessage(convID int64, seq int) error
}

type JSONStore struct{ Dir string }

func NewJSON(dir string) (*JSONStore, error) {
	for _, sub := range []string{"live", "archive"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	return &JSONStore{Dir: dir}, nil
}

func (s *JSONStore) liveDir() string { return filepath.Join(s.Dir, "live") }

func (s *JSONStore) file(id string) string { return filepath.Join(s.liveDir(), "conv-"+id+".json") }

// InsertPending：JSONStore 不做流式增量落盘（整份文件重写代价太高），
// 返回错误让调用方退回“结束时一次性 Save”。
func (s *JSONStore) InsertPending(convID int64, role string) (int, error) {
	return 0, fmt.Errorf("JSONStore 不支持流式预分配")
}

// UpdateMessage：同上，空操作。
func (s *JSONStore) UpdateMessage(convID int64, seq int, content, reasoning string, reasoningMs int64, status string) error {
	return nil
}

// DeleteMessage：同上，空操作。
func (s *JSONStore) DeleteMessage(convID int64, seq int) error { return nil }

func (s *JSONStore) Get(id string) (*Conversation, error) {
	b, err := os.ReadFile(s.file(id))
	if err != nil {
		return nil, err
	}
	var c Conversation
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	// 兼容老文件：没有 seq 的按数组顺序补上（只补一次，下次 Save 会写回）
	need := false
	for i := range c.Messages {
		if c.Messages[i].Seq == 0 {
			c.Messages[i].Seq = i + 1
			need = true
		}
	}
	_ = need
	return &c, nil
}

var seqMu sync.Mutex

func (s *JSONStore) SaveSummary(id string, summary string, upto int, model string, at time.Time) error {
	c, err := s.Get(id)
	if err != nil {
		return err
	}
	c.Summary, c.SummaryUpto, c.SummaryModel, c.SummaryAt = summary, upto, model, at
	return s.Save(c)
}

func (s *JSONStore) Save(c *Conversation) error {
	seqMu.Lock() // 单进程内串行；跨进程靠文件 flock（writeProfiles 那套同款思路）
	maxSeq := 0
	for _, m := range c.Messages {
		if m.Seq > maxSeq {
			maxSeq = m.Seq
		}
	}
	for i := range c.Messages {
		if c.Messages[i].Seq == 0 {
			maxSeq++
			c.Messages[i].Seq = maxSeq
		}
	}
	seqMu.Unlock()
	c.UpdatedAt = time.Now()
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.file(c.ID) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.file(c.ID)) // 原子替换
}

func (s *JSONStore) archiveDir() string { return filepath.Join(s.Dir, "archive") }

func (s *JSONStore) ListArchived() ([]*Conversation, error) {
	dir := s.archiveDir()
	if _, err := os.Stat(dir); err != nil {
		return nil, nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []*Conversation
	for _, e := range ents {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var c Conversation
		if json.Unmarshal(b, &c) == nil {
			out = append(out, &c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

// ArchiveInactiveBefore：JSON 实现（按 UpdatedAt 判断）
func (s *JSONStore) ArchiveInactiveBefore(t time.Time) (int, error) {
	list, err := s.List()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range list {
		if c.UpdatedAt.Before(t) {
			if err := s.Archive(c.ID); err == nil {
				n++
			}
		}
	}
	return n, nil
}

func (s *JSONStore) Archive(id string) error {
	_ = os.MkdirAll(s.archiveDir(), 0o755)
	return os.Rename(s.file(id), filepath.Join(s.archiveDir(), "conv-"+id+".json"))
}

func (s *JSONStore) Restore(id string) error {
	return os.Rename(filepath.Join(s.archiveDir(), "conv-"+id+".json"), s.file(id))
}

// Delete：hard=false 时只归档（可恢复），hard=true 才真删（含归档副本）。
func (s *JSONStore) Delete(id string, hard bool) error {
	if !hard {
		return s.Archive(id)
	}
	_ = os.Remove(filepath.Join(s.archiveDir(), "conv-"+id+".json"))
	return os.Remove(s.file(id))
}

func (s *JSONStore) List() ([]*Conversation, error) {
	ents, err := os.ReadDir(s.liveDir())
	if err != nil {
		return nil, err
	}
	var out []*Conversation
	for _, e := range ents {
		if len(e.Name()) < 5 || e.Name()[:5] != "conv-" || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		id := e.Name()[5 : len(e.Name())-5]
		if c, err := s.Get(id); err == nil {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

// FirstAt（JSONStore）：扫一遍会话，取最早的消息时间。
func (s *JSONStore) FirstAt() (time.Time, error) {
	list, err := s.List()
	if err != nil {
		return time.Time{}, err
	}
	var first time.Time
	for _, c := range list {
		if !c.CreatedAt.IsZero() && (first.IsZero() || c.CreatedAt.Before(first)) {
			first = c.CreatedAt
		}
	}
	return first, nil
}
