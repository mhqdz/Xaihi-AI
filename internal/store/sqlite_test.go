package store

import (
	"path/filepath"
	"strconv"
	"testing"

	"xaihi/internal/llm"
)

func newSQ(t *testing.T) *SQLiteStore {
	t.Helper()
	s, err := NewSQLite(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return s
}

func TestSQLiteCreateAndAppend(t *testing.T) {
	s := newSQ(t)
	c := &Conversation{Title: "新会话", Persona: "xaihi"}
	if err := s.Save(c); err != nil {
		t.Fatalf("save: %v", err)
	}
	if c.ID == "" || c.ID == "0" {
		t.Fatalf("期望自增 id，得到 %q", c.ID)
	}

	c.Messages = append(c.Messages, Message{Role: "user", Content: "第一句"})
	if err := s.Save(c); err != nil {
		t.Fatalf("save2: %v", err)
	}
	c.Messages = append(c.Messages, Message{Role: "assistant", Content: "回复"})
	if err := s.Save(c); err != nil {
		t.Fatalf("save3: %v", err)
	}

	got, err := s.Get(c.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(got.Messages) != 2 {
		t.Fatalf("期望 2 条消息（不重复插入），得到 %d", len(got.Messages))
	}
	if got.Persona != "xaihi" {
		t.Errorf("persona 归属没有往返：%q", got.Persona)
	}
	if got.Messages[0].Seq == 0 || got.Messages[0].Seq >= got.Messages[1].Seq {
		t.Fatalf("seq 应为递增正整数，得到 %d, %d", got.Messages[0].Seq, got.Messages[1].Seq)
	}
	if got.Messages[1].Content != "回复" {
		t.Fatalf("内容丢了: %q", got.Messages[1].Content)
	}
}

func TestSQLiteToolCallsRoundTrip(t *testing.T) {
	s := newSQ(t)
	c := &Conversation{Title: "t"}
	_ = s.Save(c)
	c.Messages = append(c.Messages,
		Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call_1", Type: "function",
			Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}}}},
		Message{Role: "tool", ToolCallID: "call_1", ToolResult: "[exit 0] ok"},
	)
	if err := s.Save(c); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, _ := s.Get(c.ID)
	if len(got.Messages) != 2 || len(got.Messages[0].ToolCalls) != 1 {
		t.Fatalf("tool_calls 未正确往返: %+v", got.Messages)
	}
	if got.Messages[0].ToolCalls[0].Function.Name != "bash" {
		t.Fatalf("函数名丢了: %+v", got.Messages[0].ToolCalls[0])
	}
	if got.Messages[1].ToolResult == nil {
		t.Fatalf("tool_result 丢了")
	}
}

func TestSQLiteArchiveRestoreList(t *testing.T) {
	s := newSQ(t)
	a := &Conversation{Title: "a"}
	b := &Conversation{Title: "b"}
	_ = s.Save(a)
	_ = s.Save(b)

	if err := s.Archive(a.ID); err != nil {
		t.Fatalf("archive: %v", err)
	}
	live, _ := s.List()
	if len(live) != 1 || live[0].ID != b.ID {
		t.Fatalf("活跃列表不对: %+v", live)
	}
	arch, _ := s.ListArchived()
	if len(arch) != 1 || arch[0].ID != a.ID {
		t.Fatalf("归档列表不对: %+v", arch)
	}
	if _, err := s.Get(a.ID); err == nil {
		t.Fatalf("归档会话不应出现在 Get（当前实现限定 archived=0）")
	}
	if err := s.Restore(a.ID); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := s.Get(a.ID); err != nil {
		t.Fatalf("恢复后应可读: %v", err)
	}
}

func TestSQLiteNextIDsUnique(t *testing.T) {
	s := newSQ(t)
	seen := map[string]bool{}
	for i := 0; i < 5; i++ {
		c := &Conversation{Title: "x"}
		if err := s.Save(c); err != nil {
			t.Fatalf("save: %v", err)
		}
		if seen[c.ID] {
			t.Fatalf("重复 id: %s", c.ID)
		}
		seen[c.ID] = true
	}
}

// 硬删会话必须把引用它的东西一起处理：
// 钩子解绑（不删，可能还被外部脚本 trigger）、outbox 清掉、消息清掉。
// 会话 1445 那起事故就是"删了会话，钩子还指着它"。
func TestDeleteUnbindsHooksAndCleansRefs(t *testing.T) {
	st, err := NewSQLite(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}

	c := &Conversation{Title: "要删的会话"}
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	id, _ := strconv.ParseInt(c.ID, 10, 64)

	// 建最小的引用表（真实 DDL 在 hook 包/迁移里；这里只验证 Delete 的行为）
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS hooks(name TEXT PRIMARY KEY, conv_id INTEGER NOT NULL DEFAULT 0, updated_at TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS outbox(id INTEGER PRIMARY KEY AUTOINCREMENT, conv_id INTEGER NOT NULL, origin TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT '', text TEXT NOT NULL DEFAULT '', created_at TEXT NOT NULL DEFAULT '', delivered_at TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS tasks(id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL DEFAULT '', parent_conv INTEGER NOT NULL DEFAULT 0, child_conv INTEGER NOT NULL DEFAULT 0)`,
	} {
		if _, err := st.db.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}

	// 挂一个钩子 + 一条 outbox
	if _, err := st.db.Exec(`INSERT INTO hooks(name,conv_id,updated_at) VALUES('t-hook',?,'2026-01-01T00:00:00Z')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO outbox(conv_id,origin,status,text,created_at) VALUES(?,'timer','pending','hi','2026-01-01T00:00:00Z')`, id); err != nil {
		t.Fatal(err)
	}

	if err := st.Delete(c.ID, true); err != nil {
		t.Fatal(err)
	}

	var conv int64
	_ = st.db.QueryRow(`SELECT conv_id FROM hooks WHERE name='t-hook'`).Scan(&conv)
	if conv != 0 {
		t.Errorf("钩子应该解绑成 0（收件箱），实际 %d", conv)
	}
	var n int
	_ = st.db.QueryRow(`SELECT count(*) FROM outbox WHERE conv_id=?`, id).Scan(&n)
	if n != 0 {
		t.Errorf("outbox 应该清掉，还剩 %d", n)
	}
	_ = st.db.QueryRow(`SELECT count(*) FROM messages WHERE conv_id=?`, id).Scan(&n)
	if n != 0 {
		t.Errorf("messages 应该清掉，还剩 %d", n)
	}
	if _, err := st.Get(c.ID); err == nil {
		t.Error("会话本体应该已经删掉")
	}
}
