package hook

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newManager(t *testing.T) (*Manager, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	m, err := New(filepath.Join(t.TempDir(), "xaihi.db"), t.TempDir(), func(ctx context.Context, d Def, text string) error {
		calls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, calls
}

// 触发是异步的：等它真的跑起来（有上限，避免测试挂死）
func waitCalls(t *testing.T, calls *atomic.Int32, want int32) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if calls.Load() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等不到 %d 次调用（当前 %d）", want, calls.Load())
}

func TestLoadAndTrigger(t *testing.T) {
	m, calls := newManager(t)
	if err := m.Add(Def{Name: "game", Mode: ModeSpeak, Prompt: "我从游戏出来了"}); err != nil {
		t.Fatal(err)
	}
	if got := m.Names(); len(got) != 1 || got[0] != "game" {
		t.Fatalf("Names = %v", got)
	}
	msg, err := m.Trigger(context.Background(), "game", map[string]any{"app": "steam"})
	if err != nil {
		t.Fatalf("Trigger: %v", err)
	}
	waitCalls(t, calls, 1)
	if !strings.Contains(msg, "1/10") {
		t.Errorf("配额提示不对: %s", msg)
	}
}

// 同一天内配额会耗尽；跨天清零（fired_day 记在库里，重启也不丢）
func TestQuota(t *testing.T) {
	m, _ := newManager(t)
	m.SetCooldownOverride(-1) // 背靠背触发，别让 3s 冷却卡住配额测试
	if err := m.Add(Def{Name: "q", Prompt: "p", QuotaPerDay: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Trigger(context.Background(), "q", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Trigger(context.Background(), "q", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Trigger(context.Background(), "q", nil); err == nil {
		t.Fatal("第三次应该被配额拒绝")
	}
	if used := m.Used("q"); used != 2 {
		t.Fatalf("计数 = %d", used)
	}
}

func TestUnknownHook(t *testing.T) {
	m, _ := newManager(t)
	if _, err := m.Trigger(context.Background(), "nope", nil); err == nil {
		t.Fatal("不存在的钩子应该报错")
	}
}

// 上下文里必须带触发器名字和数据
func TestBuildText(t *testing.T) {
	d := Def{Name: "game", Prompt: "我从游戏出来了", Mode: ModeSpeak}
	got := BuildText(d, map[string]any{"app": "steam"})
	if !strings.Contains(got, "[触发器 game]") || !strings.Contains(got, `"app":"steam"`) {
		t.Errorf("BuildText = %q", got)
	}
	if !strings.Contains(got, "我从游戏出来了") {
		t.Errorf("缺 prompt: %q", got)
	}
	if s := BuildText(Def{Name: "s", Prompt: "p", Mode: ModeSilent}, nil); !strings.Contains(s, "静默") {
		t.Errorf("静默模式没提示: %q", s)
	}
}

func TestValidateName(t *testing.T) {
	bad := []string{"../evil", "a/b", "A-B", "", "有中文", strings.Repeat("x", 40)}
	for _, n := range bad {
		if err := Validate(Def{Name: n, Prompt: "p"}); err == nil {
			t.Errorf("%q 应该被拒", n)
		}
	}
	if err := Validate(Def{Name: "ok-name_1", Prompt: "p"}); err != nil {
		t.Errorf("合法名字被拒: %v", err)
	}
}

func TestValidateFields(t *testing.T) {
	if err := Validate(Def{Name: "x", Prompt: "  "}); err == nil {
		t.Error("空 prompt 应该被拒")
	}
	if err := Validate(Def{Name: "x", Prompt: "p", Mode: "loud"}); err == nil {
		t.Error("非法 mode 应该被拒")
	}
	if err := Validate(Def{Name: "x", Prompt: "p", QuotaPerDay: 999}); err == nil {
		t.Error("超配额上限应该被拒")
	}
	if err := Validate(Def{Name: "x", Prompt: "p", CooldownS: -1}); err == nil {
		t.Error("负冷却应该被拒")
	}
	// once 和 standing 互斥：standing 要一直被外部引用
	if err := Validate(Def{Name: "x", Prompt: "p", Once: true, Class: ClassStanding}); err == nil {
		t.Error("standing + once 应该被拒")
	}
	if err := Validate(Def{Name: "x", Prompt: "p", Class: "loud"}); err == nil {
		t.Error("非法 class 应该被拒")
	}
}

// once 钩子：触发一次 → 归档；再触发 → 报"没有这个钩子"
func TestOnceArchivesAfterFire(t *testing.T) {
	m, calls := newManager(t)
	if err := m.Add(Def{Name: "wake", Prompt: "去看看", Once: true, Class: ClassTransient}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Trigger(context.Background(), "wake", nil); err != nil {
		t.Fatal(err)
	}
	waitCalls(t, calls, 1)
	for i := 0; i < 200; i++ {
		if !m.Has("wake") {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("once 钩子触发后应该自动归档")
}

// TTL 到期：再触发要报"已到期归档"（惰性过期；Sweep 管的是没人来触发的）
func TestTTLExpiresOnTrigger(t *testing.T) {
	m, _ := newManager(t)
	if err := m.Add(Def{Name: "late", Prompt: "p", Class: ClassTransient, TTLH: 1}); err != nil {
		t.Fatal(err)
	}
	// 把 expires_at 拨到过去（模拟注册了很久没人理）
	if _, err := m.db.db.Exec(`UPDATE hooks SET expires_at=? WHERE name='late'`,
		time.Now().Add(-time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	m.Load()
	if _, err := m.Trigger(context.Background(), "late", nil); err == nil {
		t.Fatal("到期的钩子应该拒绝触发")
	}
	for _, d := range m.List() {
		if d.Name == "late" {
			t.Fatal("到期的钩子应该已归档")
		}
	}
}

// SweepTables：到期未触发的钩子被归档并上报（把静默失败变可见）
func TestSweepExpiresUnfired(t *testing.T) {
	m, _ := newManager(t)
	noticed := false
	m.Notify = func(string) { noticed = true }
	if err := m.Add(Def{Name: "never", Prompt: "p", Class: ClassTransient, TTLH: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.db.Exec(`UPDATE hooks SET expires_at=? WHERE name='never'`,
		time.Now().Add(-2*time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	expired, err := m.SweepTables()
	if err != nil {
		t.Fatal(err)
	}
	if len(expired) != 1 || expired[0] != "never" {
		t.Fatalf("应该上报 never，得到 %v", expired)
	}
	if !noticed {
		t.Error("Notify 应该被调用")
	}
	for _, d := range m.List() {
		if d.Name == "never" {
			t.Fatal("到期未触发的应该已归档")
		}
	}
}

// 绑定的会话没了：Load 时要警告（引用腐烂显性化，不再静默回落）
func TestLoadWarnsDeadConv(t *testing.T) {
	m, _ := newManager(t)
	if err := m.Add(Def{Name: "bound", Prompt: "p", ConvID: 987654}); err != nil {
		t.Fatal(err)
	}
	warns := m.Load()
	found := false
	for _, w := range warns {
		if strings.Contains(w, "bound") && strings.Contains(w, "987654") {
			found = true
		}
	}
	if !found {
		t.Fatalf("应该警告绑定会话不存在：%v", warns)
	}
}

// 旧文件迁移：一次性导入，绑定会话已死的被清零，旧文件挪到 .imported/
func TestMigrateFiles(t *testing.T) {
	base := t.TempDir()
	dbPath := filepath.Join(base, "xaihi.db")
	dir := filepath.Join(base, "hooks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "old.json"),
		[]byte(`{"name":"old","mode":"speak","prompt":"老钩子","conv_id":999999}`), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := New(dbPath, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defs := m.List()
	if len(defs) != 1 || defs[0].Name != "old" {
		t.Fatalf("迁移后应该有 old：%+v", defs)
	}
	if defs[0].CreatedBy != "migrated" || defs[0].ClassOr() != ClassStanding {
		t.Fatalf("迁移来源/类别不对：%+v", defs[0])
	}
	if defs[0].ConvID != 0 {
		t.Fatalf("死会话绑定应该被清零：%+v", defs[0])
	}
	if _, err := os.Stat(filepath.Join(dir, "old.json")); !os.IsNotExist(err) {
		t.Fatal("旧文件应该被挪到 hooks.imported/")
	}
	if _, err := os.Stat(filepath.Join(dir, ".imported", "old.json")); err == nil {
		t.Fatal("留档应该在同级目录，不是活跃目录的子目录")
	}
	if _, err := os.Stat(dir + ".imported/old.json"); err != nil {
		t.Fatalf("hooks.imported/ 里应该有留档: %v", err)
	}
}

// uses：次数上限是新模型的生命周期旋钮（替代 once/class）。
// 1 = 一次性；N = 最多 N 次；0 = 不限。用完归档，不留悬空定义。
func TestMaxUses(t *testing.T) {
	m, calls := newManager(t)
	m.SetCooldownOverride(-1)

	if err := m.Add(Def{Name: "u2", Prompt: "p", MaxUses: 2}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := m.Trigger(context.Background(), "u2", nil); err != nil {
			t.Fatalf("第 %d 次应该成功: %v", i+1, err)
		}
		// 触发是异步的，等它跑完再判断归档
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := m.Trigger(context.Background(), "u2", nil); err == nil {
		t.Fatal("用完 2 次后应该拒绝")
	}
	if m.Has("u2") {
		t.Error("用完的钩子应该从定义里消失")
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("实际只该跑 2 次，跑了 %d", got)
	}
}

// uses=1 等价于旧的 once：触发一次后归档
func TestMaxUsesOneArchivesAfterFire(t *testing.T) {
	m, calls := newManager(t)
	m.SetCooldownOverride(-1)
	if err := m.Add(Def{Name: "u1", Prompt: "p", MaxUses: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Trigger(context.Background(), "u1", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if m.Has("u1") {
		t.Error("uses=1 触发后应归档")
	}
	if _, err := m.Trigger(context.Background(), "u1", nil); err == nil {
		t.Error("归档后不该还能触发")
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("只该跑 1 次，跑了 %d", got)
	}
}
