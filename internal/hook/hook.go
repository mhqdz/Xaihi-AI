// Package hook：触发器（事件钩子）。
//
// 设计：**判断在哪醒由外部决定，agent 只负责"被叫醒之后做什么"**。
// 定时、进程出现/消失、文件变化这些确定性条件交给 cron / inotifywait / 系统脚本，
// 它们调 `POST /api/trigger` 或 `xaihi trigger <名字>`；xaihi 只做：
//
//	查配额 → 查冷却 → 组装上下文 → 在一个固定会话里跑一轮
//
// 典型接法（2026-12 的教训：钩子不会自己响，需要有人去敲）：
//
//	跟在脚本后面 —— 跑完叫醒自己：
//	  systemd-run --user --unit=<任务> bash -c '<脚本> && xaihi trigger <名字>'
//	N 分钟后 —— 定时唤醒：
//	  systemd-run --user --on-active=Nmin xaihi trigger <名字>
//
// 定义存 xaihi.db 的 hooks 表（此前是目录散文件，agent 用 bash 绕过工具手写
// 曾把一个已删除的会话 id 抄进去 —— 见 docs/AUDIT.md 的 hook 事故）。
// 文件通道已关闭；注册只走对话内的 hook_add 工具（它会把当前会话记进 conv_id）。
// 调度归 systemd/cron，触发归 xaihi trigger / /api/trigger —— 这两件事都不该进 xaihi。
//
// 生命周期是类别不是倒计时：
//
//	standing  常驻：外部脚本长期按名字引用（weekly-report 的 timer），无 TTL
//	transient agent 给自己排的唤醒：默认 once + 48h，触发即归档、到期未触发即亡
//
// 防失控靠三层：配额（每天）→ 冷却（秒级）→ 生命周期（once/ttl，钩子不会赖着不走）。
package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// 默认值
const (
	DefaultQuota    = 10              // 每个钩子每天最多触发几次
	DefaultCooldown = 3 * time.Second // 防脚本抖动（inotify 连环、脚本写错）
)

// Mode：speak = 让它说话；silent = 只做事、不主动开口
const (
	ModeSpeak  = "speak"
	ModeSilent = "silent"
)

// Def 是一个钩子的定义 + 生命周期。
type Def struct {
	Name        string `json:"name"`
	Mode        string `json:"mode"`
	Prompt      string `json:"prompt"`
	QuotaPerDay int    `json:"quota_per_day"`
	CooldownS   int    `json:"cooldown_s"`
	// ConvID：钩子属于哪个会话（在哪儿交代的事，就在哪儿回话）。
	// 0 = 收件箱（没有绑定的会话，比如 CLI 建的）。
	ConvID int64 `json:"conv_id,omitempty"`
	// 生命周期
	//
	// 新模型只有两个正交旋钮（2026-12-09 起）：
	//   MaxUses  最多触发几次（0 = 不限，1 = 一次性）
	//   TTLH     多少小时内没触发就归档（0 = 不限期）
	// class / once 是旧模型，保留只为读老数据，新代码不要写它们。
	MaxUses       int    `json:"max_uses,omitempty"`
	Class         string `json:"class,omitempty"` // 旧：standing | transient
	Once          bool   `json:"once,omitempty"`  // 旧：等价于 MaxUses=1
	TTLH          int    `json:"ttl_h,omitempty"`
	CreatedAt     string `json:"created_at,omitempty"`
	UpdatedAt     string `json:"updated_at,omitempty"`
	ExpiresAt     string `json:"expires_at,omitempty"`
	FiredAt       string `json:"fired_at,omitempty"`
	FiredDay      string `json:"-"` // 配额计数所在的天（跨天清零）
	FiredDayCount int    `json:"-"`
	FiredCount    int    `json:"fired_count,omitempty"`
	Status        string `json:"status,omitempty"`
	CreatedBy     string `json:"created_by,omitempty"`
}

// QuotaOrDefault / CooldownOrDefault：给 CLI 展示用（0 表示默认）
func (d Def) QuotaOrDefault() int    { return d.quota() }
func (d Def) CooldownOrDefault() int { return int(d.cooldown() / time.Second) }

func (d Def) quota() int {
	if d.QuotaPerDay > 0 {
		return d.QuotaPerDay
	}
	return DefaultQuota
}

func (d Def) cooldown() time.Duration {
	if d.CooldownS > 0 {
		return time.Duration(d.CooldownS) * time.Second
	}
	return DefaultCooldown
}

// ClassOr：入库时把"空值 = 约定默认"显式化（空 = transient）。
// 展示层（工具/CLI）也用它，所以导出。
func (d Def) ClassOr() string {
	if d.Class == ClassStanding || d.Class == ClassTransient {
		return d.Class
	}
	return ClassTransient
}

func (d Def) status() string {
	if d.Status == StatusArchived || d.Status == StatusExpired {
		return d.Status
	}
	return StatusActive
}

func (d Def) expiresAt() string {
	if d.ClassOr() == ClassStanding || d.ExpiresAt != "" {
		return d.ExpiresAt
	}
	ttl := d.TTLH
	if ttl <= 0 {
		ttl = DefaultTTLH
	}
	return time.Now().Add(time.Duration(ttl) * time.Hour).Format(time.RFC3339)
}

// Run 由调用方注入：真正"叫醒一轮 agent"的动作。
type Run func(ctx context.Context, d Def, text string) error

// Notify 到期未触发的提醒（链路可能断了，得让人知道）——由调用方接收件箱。
type Notify func(text string)

// Manager 管所有钩子：加载、配额、冷却、分发、生命周期。
type Manager struct {
	Run    Run
	Notify Notify

	mu     sync.Mutex
	db     *backend
	defs   map[string]Def
	lastAt map[string]time.Time
	dir    string // 旧文件迁移用（hooks.imported/ 的来源）

	cdOverride time.Duration // 冷却覆盖：0 = 用钩子自己的值（测试/批处理用）
	onErr      func(hook string, err error)
	onReloadFn func(names []string)
}

// New 建管理器：打开/创建 hooks 表；表为空且旧文件还在时自动迁移。
// 同进程内请用 Open（带缓存），避免 tools 和 web 各开一个连接。
func New(dbPath, legacyDir string, run Run) (*Manager, error) {
	dbh, err := openDB(dbPath)
	if err != nil {
		return nil, err
	}
	b := &backend{db: dbh}
	m := &Manager{Run: run, db: b, defs: map[string]Def{}, lastAt: map[string]time.Time{}, dir: legacyDir}
	if imported, warns := b.migrateFiles(legacyDir); imported > 0 {
		for _, w := range warns {
			logWarn("钩子迁移：%s", w)
		}
		logWarn("钩子迁移：导入 %d 个（旧文件已挪到 %s.imported/）", imported, legacyDir)
	}
	if warns := m.Load(); len(warns) > 0 {
		for _, w := range warns {
			logWarn("钩子装载：%s", w)
		}
	}
	return m, nil
}

var (
	openMu sync.Mutex
	opened = map[string]*Manager{}
)

// Open 同进程单例：web 装配、agent 工具、CLI 共用一个 Manager，
// 避免各开一个 sqlite 连接各持一份 defs 缓存。
// run 可为 nil（CLI 只做 add/list/rm，不触发）；web 拿到后用 SetRun 补上。
func Open(dbPath, legacyDir string, run Run) (*Manager, error) {
	openMu.Lock()
	defer openMu.Unlock()
	if m, ok := opened[dbPath]; ok {
		if run != nil && m.Run == nil {
			m.Run = run
		}
		return m, nil
	}
	m, err := New(dbPath, legacyDir, run)
	if err != nil {
		return nil, err
	}
	opened[dbPath] = m
	return m, nil
}

// SetCooldownOverride：把冷却统一改成指定值（0 = 恢复按钩子自己的配置）。
// 测试里触发是背靠背的，3 秒默认冷却会把测试卡死；批处理场景也用得上。
func (m *Manager) SetCooldownOverride(d time.Duration) { m.cdOverride = d }

// SetRun / SetNotify：web 装配时补回调（Open 可能先被 tools/CLI 拿到）。
func (m *Manager) SetRun(f Run)                           { m.Run = f }
func (m *Manager) SetNotify(f Notify)                     { m.Notify = f }
func (m *Manager) OnError(f func(hook string, err error)) { m.onErr = f }
func (m *Manager) OnReload(f func(names []string))        { m.onReloadFn = f }

// Load 从表里重读 active 钩子。返回需要暴露的警告
// （含"绑定的会话已不存在"——引用腐烂在这里显性化，而不是触发时静默回落）。
func (m *Manager) Load() []string {
	defs, err := m.db.list()
	var warns []string
	if err != nil {
		warns = append(warns, "读钩子表: "+err.Error())
	}
	for _, d := range defs {
		if d.ConvID > 0 && !m.db.convExists(d.ConvID) {
			warns = append(warns, fmt.Sprintf("%s: 绑定的会话 %d 已不存在，触发时将落到收件箱", d.Name, d.ConvID))
		}
	}
	m.mu.Lock()
	m.defs = map[string]Def{}
	for _, d := range defs {
		m.defs[d.Name] = d
	}
	m.mu.Unlock()
	return warns
}

// Watch 周期性重读（别的进程改了钩子表——比如 CLI add——5 秒内可见）。
func (m *Manager) Watch(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Second
	}
	last := ""
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			v := m.db.version()
			if v == last {
				continue
			}
			last = v
			if warns := m.Load(); len(warns) > 0 {
				for _, w := range warns {
					m.reportErr("load", fmt.Errorf("%s", w))
				}
			}
			m.onReload()
		}
	}
}

func (m *Manager) onReload() {
	m.mu.Lock()
	f := m.onReloadFn
	names := make([]string, 0, len(m.defs))
	for k := range m.defs {
		names = append(names, k)
	}
	m.mu.Unlock()
	sort.Strings(names)
	if f != nil {
		f(names)
	}
}

// Names 当前 active 的钩子（排序，给 help/调试用）
func (m *Manager) Names() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.defs))
	for k := range m.defs {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Has 有没有注册这个钩子（内置事件源用：没注册就安静跳过，别报错刷日志）
func (m *Manager) Has(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.defs[name]
	return ok
}

// Trigger 触发一次。返回给人看的一句话（也会被写进模型上下文）。
//
// 检查顺序：存在性 → 到期 → 冷却 → 配额。
// 到期放在最前：一个已经死了的钩子不该再消耗任何检查。
func (m *Manager) Trigger(ctx context.Context, name string, data map[string]any) (string, error) {
	m.mu.Lock()
	d, ok := m.defs[name]
	if !ok {
		m.mu.Unlock()
		return "", fmt.Errorf("没有这个钩子：%s（可用：%s）", name, strings.Join(m.Names(), ", "))
	}
	// 到期未触发的钩子：到这里才发现也归档（惰性过期；Sweep 管的是没人来触发的）
	if d.ClassOr() == ClassTransient && d.ExpiresAt != "" {
		if t, e := time.Parse(time.RFC3339, d.ExpiresAt); e == nil && time.Now().After(t) {
			logCheck("归档过期钩子", m.db.setStatus(name, StatusExpired))
			delete(m.defs, name)
			m.mu.Unlock()
			return "", fmt.Errorf("钩子 %s 已到期未触发，归档了（链路可能断了）", name)
		}
	}
	// 负值 = 完全跳过冷却（测试背靠背触发用）
	cd := d.cooldown()
	if m.cdOverride > 0 {
		cd = m.cdOverride
	}
	skipCD := m.cdOverride < 0
	if last, seen := m.lastAt[name]; seen && !skipCD && time.Since(last) < cd {
		m.mu.Unlock()
		return "", fmt.Errorf("太快了：%s 刚触发过（冷却 %s）", name, cd)
	}
	m.mu.Unlock()

	// 次数上限（max_uses）：这是钩子的"寿命"，和每天配额是两件事。
	// 1 = 一次性；N = 最多 N 次；0 = 不限。用完就归档，不留悬空定义。
	if d.MaxUses > 0 && d.FiredCount >= d.MaxUses {
		_ = m.db.setStatus(name, StatusArchived)
		m.mu.Lock()
		delete(m.defs, name)
		m.mu.Unlock()
		return "", fmt.Errorf("钩子 %s 已经用完 %d 次，归档了", name, d.MaxUses)
	}
	used, allowed, err := m.db.bumpFired(name, d.QuotaPerDay)
	if err != nil {
		return "", fmt.Errorf("记配额失败：%w", err)
	}
	if !allowed {
		return "", fmt.Errorf("%s 今天已经触发满 %d 次了（防失控，明天恢复）", name, d.quota())
	}
	// 累计次数要从库里重新读：m.defs 里的 Def 是注册时的快照，FiredCount 不会自己涨。
	// 不重读的话 "用完即归档" 永远判不到（第一版就踩了这个）。
	fired := d.FiredCount
	if cur, ok, e := m.db.get(name); e == nil && ok {
		fired = cur.FiredCount
	}
	m.mu.Lock()
	m.lastAt[name] = time.Now()
	m.mu.Unlock()

	text := BuildText(d, data)
	// 异步叫醒：触发接口必须立刻返回（脚本里 curl 不该被模型跑几分钟卡住）。
	// once 钩子在 Run 成功后归档 —— 用完即走，不靠谁记得打扫。
	go func() {
		if err := m.Run(context.Background(), d, text); err != nil {
			m.reportErr(name, err)
			return
		}
		if d.Once || (d.MaxUses > 0 && fired >= d.MaxUses) {
			if err := m.db.setStatus(name, StatusArchived); err == nil {
				m.mu.Lock()
				delete(m.defs, name)
				m.mu.Unlock()
			}
		}
	}()
	return fmt.Sprintf("已触发 %s（今天第 %d/%d 次）", name, used, d.quota()), nil
}

// BuildText 组装给模型的那段话：**必须带触发器和数据**，
// 否则模型不知道为什么被叫醒，会像无缘无故被吵醒一样乱猜。
func BuildText(d Def, data map[string]any) string {
	var b strings.Builder
	b.WriteString("[触发器 " + d.Name + "]")
	if len(data) > 0 {
		if raw, err := json.Marshal(data); err == nil {
			b.WriteString(" 数据：" + string(raw))
		}
	}
	b.WriteString("\n\n" + d.Prompt)
	if d.Mode == ModeSilent {
		b.WriteString("\n\n（这是静默触发：做该做的事，不要主动输出消息。）")
	}
	return b.String()
}

func (m *Manager) reportErr(name string, err error) {
	m.mu.Lock()
	f := m.onErr
	m.mu.Unlock()
	if f != nil {
		f(name, err)
	}
}

// Used 某钩子今天已用次数（测试/调试用）
func (m *Manager) Used(name string) int {
	d, ok, _ := m.db.get(name)
	if !ok {
		return 0
	}
	today := time.Now().Format("2006-01-02")
	if d.FiredDay != today {
		return 0
	}
	return d.FiredDayCount
}

// ---------- 注册（只走这里；文件通道已关闭，见包注释） ----------

// Add 校验并入库（只有对话内的 hook_add 工具会调它）。
func (m *Manager) Add(d Def) error {
	if err := Validate(d); err != nil {
		return err
	}
	if d.CreatedBy == "" {
		d.CreatedBy = "tool"
	}
	if err := m.db.upsert(d); err != nil {
		return err
	}
	if warns := m.Load(); len(warns) > 0 {
		for _, w := range warns {
			logWarn("钩子装载：%s", w)
		}
	}
	m.onReload()
	return nil
}

// Remove 删除一个钩子。
func (m *Manager) Remove(name string) error {
	if err := m.db.remove(name); err != nil {
		return err
	}
	m.mu.Lock()
	delete(m.defs, name)
	m.mu.Unlock()
	m.onReload()
	return nil
}

// List 全部 active 钩子（CLI/工具展示用，带生命周期字段）。
func (m *Manager) List() []Def {
	defs, _ := m.db.list()
	sort.Slice(defs, func(i, j int) bool { return defs[i].Name < defs[j].Name })
	return defs
}
