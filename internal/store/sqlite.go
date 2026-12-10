package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"xaihi/internal/logx"

	_ "modernc.org/sqlite"

	"xaihi/internal/llm"
)

// SQLiteStore：一个会话一行，消息一列一行（消息只追加，不二次编辑）。
type SQLiteStore struct{ db *sql.DB }

func ensureReasoningMs(db *sql.DB) {
	db.Exec(`ALTER TABLE messages ADD COLUMN reasoning_ms INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE messages ADD COLUMN tool_ms INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`ALTER TABLE messages ADD COLUMN status TEXT NOT NULL DEFAULT ''`)
}

func NewSQLite(dir string) (*SQLiteStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "xaihi.db")+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// 老库补列（kv 一开始只有 map，没有顺序）；重复执行是空操作
	_, _ = db.Exec(`ALTER TABLE conversations ADD COLUMN kv_seq TEXT NOT NULL DEFAULT ''`)
	// 会话记住自己用哪个 profile（老库补列，重复执行是空操作）
	_, _ = db.Exec(`ALTER TABLE conversations ADD COLUMN profile TEXT NOT NULL DEFAULT ''`)
	// 会话创建时固化人格归属；dreaming 按它过滤 transcripts。
	_, _ = db.Exec(`ALTER TABLE conversations ADD COLUMN persona TEXT NOT NULL DEFAULT ''`)
	// 本会话实测的"字符/token"比例（上游 usage 折算；0 = 还没测过）
	_, _ = db.Exec(`ALTER TABLE conversations ADD COLUMN chars_per_token REAL NOT NULL DEFAULT 0`)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS conversations(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  title TEXT NOT NULL DEFAULT '',
  summary TEXT NOT NULL DEFAULT '',
  summary_upto INTEGER NOT NULL DEFAULT 0,
  summary_model TEXT NOT NULL DEFAULT '',
  summary_at TEXT,
  kv TEXT NOT NULL DEFAULT '{}',
  profile TEXT NOT NULL DEFAULT '',
  persona TEXT NOT NULL DEFAULT '',
  kv_seq TEXT NOT NULL DEFAULT '', 
  chars_per_token REAL NOT NULL DEFAULT 0,
  archived INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS messages(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  seq INTEGER NOT NULL DEFAULT 0,
  conv_id INTEGER NOT NULL,
  role TEXT NOT NULL,
  content TEXT NOT NULL DEFAULT '',
  reasoning TEXT NOT NULL DEFAULT '',
  reasoning_ms INTEGER NOT NULL DEFAULT 0,
  tool_calls TEXT NOT NULL DEFAULT '',
  tool_call_id TEXT NOT NULL DEFAULT '',
  tool_result TEXT NOT NULL DEFAULT '',
  images TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL);
CREATE UNIQUE INDEX IF NOT EXISTS idx_msg_conv_seq ON messages(conv_id, seq);
`)
	if err != nil {
		return nil, err
	}
	ensureReasoningMs(db)
	if err := migrateHandoff(db); err != nil {
		return nil, err
	}
	return &SQLiteStore{db: db}, nil
}

func (s *SQLiteStore) NextID() string { return "" } // 由 AUTOINCREMENT 负责

func (s *SQLiteStore) Get(id string) (*Conversation, error) {
	// 必须严格解析：fmt.Sscanf("%d") 会忽略尾部垃圾，于是 /api/conv/51abc
	// 被当成 51，把别人的会话原样返回（200）。strconv 对 "51abc" 直接报错。
	n, perr := strconv.Atoi(strings.TrimSpace(id))
	if perr != nil || n <= 0 {
		return nil, os.ErrNotExist
	}
	var c Conversation
	var kvDummy, kvSeqDummy, sat, cat, uat string
	var kind string
	err := s.db.QueryRow(`SELECT id,title,summary,summary_upto,summary_model,COALESCE(summary_at,''),kv,kv_seq,created_at,updated_at,parent_id,kind,profile,persona,chars_per_token
		FROM conversations WHERE id=? AND archived=0`, n).
		Scan(&n, &c.Title, &c.Summary, &c.SummaryUpto, &c.SummaryModel, &sat, &kvDummy, &kvSeqDummy, &cat, &uat, &c.ParentID, &kind, &c.Profile, &c.Persona, &c.CharsPerToken)
	c.Kind = kind
	c.CreatedAt, _ = time.Parse(time.RFC3339Nano, cat)
	c.UpdatedAt, _ = time.Parse(time.RFC3339Nano, uat)
	if err != nil {
		return nil, os.ErrNotExist
	}
	c.ID = fmt.Sprint(n)
	// kv 列：会话元数据（handoff 用），不注入 prompt；kv_seq 已废弃，只读不写
	_ = json.Unmarshal([]byte(kvDummy), &c.KV)
	_ = kvSeqDummy
	if sat != "" {
		if t, err := time.Parse(time.RFC3339Nano, sat); err == nil {
			c.SummaryAt = t
		}
	}
	ms, err := s.messages(n)
	if err != nil {
		return nil, err
	}
	c.Messages = ms
	return &c, nil
}

func (s *SQLiteStore) messages(convID int) ([]Message, error) {
	rows, err := s.db.Query(`SELECT seq,role,content,reasoning,reasoning_ms,tool_calls,tool_call_id,tool_result,images,created_at,origin,tool_ms,status
		FROM messages WHERE conv_id=? ORDER BY seq`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var tc, tr, im, ca string
		var seq int
		if err := rows.Scan(&seq, &m.Role, &m.Content, &m.Reasoning, &m.ReasoningMs, &tc, &m.ToolCallID, &tr, &im, &ca, &m.Origin, &m.ToolMs, &m.Status); err != nil {
			return nil, err
		}
		m.Seq = seq
		if tc != "" {
			_ = json.Unmarshal([]byte(tc), &m.ToolCalls)
		}
		if tr != "" {
			var v any
			if json.Unmarshal([]byte(tr), &v) == nil {
				m.ToolResult = v
			}
		}
		if im != "" {
			_ = json.Unmarshal([]byte(im), &m.Images)
		}
		if t, err := time.Parse(time.RFC3339Nano, ca); err == nil {
			m.CreatedAt = t
		}
		out = append(out, m)
	}
	return out, nil
}

// InsertPending 预分配一条消息行（status=running），返回 seq。
// 流式输出期间靠它“先占位后填充”：进程崩了至少留下一条 failed 消息，而不是什么都没有。
func (s *SQLiteStore) InsertPending(convID int64, role string) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var nextSeq int
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq),0)+1 FROM messages WHERE conv_id=?`, convID).Scan(&nextSeq); err != nil {
		return 0, err
	}
	now := time.Now().Format(time.RFC3339Nano)
	if _, err := tx.Exec(`INSERT INTO messages(conv_id,seq,role,content,reasoning,reasoning_ms,tool_calls,tool_call_id,tool_result,images,created_at,origin,tool_ms,status)
		VALUES(?,?,?,'','',0,'','','','',?,'',0,'running')`, convID, nextSeq, role, now); err != nil {
		return 0, err
	}
	return nextSeq, tx.Commit()
}

// UpdateMessage 流式/收尾时更新一条已分配 seq 的消息（content/reasoning/status）。
func (s *SQLiteStore) UpdateMessage(convID int64, seq int, content, reasoning string, reasoningMs int64, status string) error {
	_, err := s.db.Exec(`UPDATE messages SET content=?, reasoning=?, reasoning_ms=?, status=? WHERE conv_id=? AND seq=?`,
		content, reasoning, reasoningMs, status, convID, seq)
	return err
}

// DeleteMessage 删掉一条按 seq 定位的消息（工具轮放弃流式占位行时用）。
func (s *SQLiteStore) DeleteMessage(convID int64, seq int) error {
	_, err := s.db.Exec(`DELETE FROM messages WHERE conv_id=? AND seq=?`, convID, seq)
	return err
}

// MarkRunningFailed 启动时把上次进程留下的 running 消息标记为 failed。
// systemd 单实例：服务启动时旧进程必然已退出，不存在“还活着但在 running”的情况。
func (s *SQLiteStore) MarkRunningFailed() (int64, error) {
	res, err := s.db.Exec(`UPDATE messages SET status='failed' WHERE status='running'`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SaveSummary：只更新摘要四列，成功后调用方才应该改内存里的 c。
func (s *SQLiteStore) SaveSummary(id string, summary string, upto int, model string, at time.Time) error {
	var sat any
	if !at.IsZero() {
		sat = at.Format(time.RFC3339Nano)
	}
	res, err := s.db.Exec(`UPDATE conversations SET summary=?,summary_upto=?,summary_model=?,summary_at=?,updated_at=? WHERE id=?`,
		summary, upto, model, sat, time.Now().Format(time.RFC3339Nano), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return os.ErrNotExist
	}
	return nil
}

func (s *SQLiteStore) Save(c *Conversation) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now()
	nStr := now.Format(time.RFC3339Nano)

	var sat any
	if !c.SummaryAt.IsZero() {
		sat = c.SummaryAt.Format(time.RFC3339Nano)
	}
	kv, _ := json.Marshal(c.KV)
	if c.ID == "" {
		res, err := tx.Exec(`INSERT INTO conversations(title,summary,summary_upto,summary_model,summary_at,kv,kv_seq,created_at,updated_at,parent_id,kind,profile,persona,chars_per_token)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.Title, c.Summary, c.SummaryUpto, c.SummaryModel, sat, string(kv), "", nStr, nStr, c.ParentID, c.Kind, c.Profile, c.Persona, c.CharsPerToken)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		c.ID = fmt.Sprint(id)
	} else {
		if _, err := tx.Exec(`UPDATE conversations SET title=?,summary=?,summary_upto=?,summary_model=?,summary_at=?,kv=?,kv_seq='',updated_at=?,parent_id=?,kind=?,profile=?,persona=?,chars_per_token=? WHERE id=?`,
			c.Title, c.Summary, c.SummaryUpto, c.SummaryModel, sat, string(kv), nStr, c.ParentID, c.Kind, c.Profile, c.Persona, c.CharsPerToken, c.ID); err != nil {
			return err
		}
	}
	// 只追加新消息（按 Seq 是否存在判断，绝不改历史 ✓）
	for i := range c.Messages {
		m := &c.Messages[i]
		// 入库前校验：内容必须是合法 UTF-8。
		// 非法字节（例如工具输出按字节截断把汉字劈开）写进库以后，
		// 同一段话在"内存里"和"重新加载后"的字节会不一致，
		// 模型侧的提示词前缀缓存会因此每轮全部作废 —— 那种 bug 极难从现象回溯。
		// 这里只报错不修复：修复要回到产生数据的地方（工具/插件）去做。
		if m.Seq == 0 && !utf8.ValidString(m.Content) {
			logx.Error("消息内容不是合法 UTF-8 conv=%s role=%s bytes=%d —— 工具/插件输出被按字节截断？",
				c.ID, m.Role, len(m.Content))
		}
		if m.Seq != 0 {
			continue
		}
		tc, _ := json.Marshal(m.ToolCalls)
		tr := ""
		if m.ToolResult != nil {
			b, _ := json.Marshal(m.ToolResult)
			tr = string(b)
		}
		im, _ := json.Marshal(m.Images)
		var nextSeq int
		if err := tx.QueryRow(`SELECT COALESCE(MAX(seq),0)+1 FROM messages WHERE conv_id=?`, c.ID).Scan(&nextSeq); err != nil {
			return err
		}
		if m.Status == "" {
			m.Status = "done" // user/tool 与普通回复落库即完整；assistant 的 running/interrupted/failed 由 agent 显式设置
		}
		origin := m.Origin
		if origin == "" {
			origin = "user"
		}
		res, err := tx.Exec(`INSERT INTO messages(conv_id,seq,role,content,reasoning,reasoning_ms,tool_calls,tool_call_id,tool_result,images,created_at,origin,tool_ms,status)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, c.ID, nextSeq, m.Role, m.Content, m.Reasoning, m.ReasoningMs, string(tc), m.ToolCallID, tr, string(im), nStr, origin, m.ToolMs, m.Status)
		if err != nil {
			return err
		}
		_ = res
		m.Seq = nextSeq // 会话内序号，回填后避免重复插入 ✓
	}
	c.UpdatedAt = now
	return tx.Commit()
}

func (s *SQLiteStore) list(archived int) ([]*Conversation, error) {
	rows, err := s.db.Query(`SELECT c.id,c.title,c.created_at,c.updated_at,(SELECT COUNT(*) FROM messages m WHERE m.conv_id=c.id),c.parent_id,c.kind
		FROM conversations c WHERE archived=? ORDER BY updated_at DESC`, archived)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Conversation
	for rows.Next() {
		var c Conversation
		var id int
		var cat, uat string
		if err := rows.Scan(&id, &c.Title, &cat, &uat, &c.MsgCount, &c.ParentID, &c.Kind); err != nil {
			return nil, err
		}
		c.CreatedAt, _ = time.Parse(time.RFC3339Nano, cat)
		c.UpdatedAt, _ = time.Parse(time.RFC3339Nano, uat)
		c.ID = fmt.Sprint(id)
		out = append(out, &c)
	}
	return out, nil
}

func (s *SQLiteStore) List() ([]*Conversation, error)         { return s.list(0) }
func (s *SQLiteStore) ListArchived() ([]*Conversation, error) { return s.list(1) }

// ArchiveInactiveBefore 把 updated_at 早于 t 的会话批量标记为归档，返回影响条数
func (s *SQLiteStore) ArchiveInactiveBefore(t time.Time) (int, error) {
	res, err := s.db.Exec(`UPDATE conversations SET archived=1 WHERE archived=0 AND updated_at < ?`,
		t.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *SQLiteStore) Archive(id string) error {
	res, err := s.db.Exec(`UPDATE conversations SET archived=1 WHERE id=?`, id)
	if err != nil {
		return err
	}
	// 影响 0 行说明这个 id 根本不存在。不返回错误的话，调用方会回 ok:true，
	// 等于告诉客户端「归档成功了」，实际什么也没发生。
	if n, _ := res.RowsAffected(); n == 0 {
		return os.ErrNotExist
	}
	return nil
}

func (s *SQLiteStore) Restore(id string) error {
	res, err := s.db.Exec(`UPDATE conversations SET archived=0 WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return os.ErrNotExist
	}
	return nil
}

// Delete：hard=false 只归档；hard=true 真删。
//
// 真删必须把"引用这个会话的东西"一起处理干净，否则会留下悬空引用。
// 这不是理论问题：会话 1445 被删后，绑在它上面的钩子还指着它，
// 触发时静默回落到收件箱 —— 谁都看不出来（见 docs/AUDIT 与 hook 迁移那段）。
//
// 引用方（改表结构时同步更新这里）：
//
//	messages.conv_id   会话内容         → 删
//	outbox.conv_id     未投递的唤醒消息 → 删
//	hooks.conv_id      钩子绑定的会话   → 解绑（=0，改回收件箱），不删钩子：
//	                   钩子是 standing 的，外部脚本可能还在 trigger 它
//	tasks.parent_conv / tasks.child_conv → 删（连带 task_steps 由调用方/清扫处理）
func (s *SQLiteStore) Delete(id string, hard bool) error {
	if !hard {
		return s.Archive(id)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// 顺序：先解绑/删引用，最后删会话本体。
	// 每一步都容错"表不存在"：老库可能还没有 hooks/outbox/tasks。
	exec := func(q string, args ...any) error {
		if _, err := tx.Exec(q, args...); err != nil && !isNoTable(err) {
			return err
		}
		return nil
	}
	if err := exec(`UPDATE hooks SET conv_id=0, updated_at=? WHERE conv_id=?`,
		time.Now().Format(time.RFC3339), id); err != nil {
		return err
	}
	if err := exec(`DELETE FROM outbox WHERE conv_id=?`, id); err != nil {
		return err
	}
	if err := exec(`DELETE FROM tasks WHERE parent_conv=? OR child_conv=?`, id, id); err != nil {
		return err
	}
	if err := exec(`DELETE FROM messages WHERE conv_id=?`, id); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM conversations WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return os.ErrNotExist
	}
	return tx.Commit()
}

var _ Store = (*SQLiteStore)(nil)
var _ = llm.ToolCall{}

// FirstAt：最早一条消息/会话的时间（前端拿它算"活跃天数"）。
// 用 messages 的最小 created_at —— 比 conversations 更准：迁移、导入的库也算。
func (s *SQLiteStore) FirstAt() (time.Time, error) {
	// created_at 是 TEXT，驱动不会自动转 time.Time —— 扫成字符串再解析。
	// 两种格式都要认：Go 侧写入的是 RFC3339，SQLite 的 datetime('now') 是空格分隔。
	raw := ""
	logx.Check("读最早消息时间", s.db.QueryRow(`SELECT COALESCE(MIN(created_at),'') FROM messages`).Scan(&raw))
	if raw == "" {
		logx.Check("读最早会话时间", s.db.QueryRow(`SELECT COALESCE(MIN(created_at),'') FROM conversations`).Scan(&raw))
	}
	if raw == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, nil
		}
	}
	return time.Time{}, nil
}

// isNoTable：老库缺表时忽略（hooks/outbox/tasks 都是后来才加的）
func isNoTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}
