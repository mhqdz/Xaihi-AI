package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"xaihi/internal/logx"
)

// Validate 校验一个待注册的钩子。名字限定小写字母数字连字符 —
// 它同时是展示名和检索键，绝不允许出现路径分隔符。
func Validate(d Def) error {
	if !reName.MatchString(d.Name) {
		return fmt.Errorf("名字只能用 a-z0-9_-（最多 32 字）：%q", d.Name)
	}
	if strings.TrimSpace(d.Prompt) == "" {
		return fmt.Errorf("prompt 不能为空")
	}
	if d.Mode == "" {
		d.Mode = ModeSpeak
	}
	if d.Mode != ModeSpeak && d.Mode != ModeSilent {
		return fmt.Errorf("mode 只能是 speak 或 silent：%q", d.Mode)
	}
	if d.QuotaPerDay == 0 {
		d.QuotaPerDay = DefaultQuota
	}
	if d.QuotaPerDay < 1 || d.QuotaPerDay > 200 {
		return fmt.Errorf("quota_per_day 要在 1..200：%d", d.QuotaPerDay)
	}
	if d.CooldownS == 0 {
		d.CooldownS = int(DefaultCooldown / time.Second)
	}
	if d.CooldownS < 0 || d.CooldownS > 3600 {
		return fmt.Errorf("cooldown_s 要在 0..3600：%d", d.CooldownS)
	}
	if d.MaxUses < 0 || d.MaxUses > 1000 {
		return fmt.Errorf("uses 要在 0..1000（0=不限）：%d", d.MaxUses)
	}
	if d.TTLH < 0 || d.TTLH > 24*365 {
		return fmt.Errorf("ttl_h 要在 0..8760（0=不限期）：%d", d.TTLH)
	}
	switch d.Class {
	case "", ClassStanding, ClassTransient:
	default:
		return fmt.Errorf("class 只能是 standing 或 transient：%q", d.Class)
	}
	// once 是"用完即走"，和常驻矛盾 —— standing 钩子不允许 once
	if d.Once && d.Class == ClassStanding {
		return fmt.Errorf("standing 钩子不能设 once（它要一直被外部引用）")
	}
	return nil
}

var reName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ---------- 小工具 ----------

func logWarn(format string, a ...any) { logx.Warn(format, a...) }

// logCheck：记录被忽略的错误（见 logx.Check 的说明）
func logCheck(what string, err error) { logx.Check(what, err) }

func jsonUnmarshal(raw []byte, v any) error { return json.Unmarshal(raw, v) }

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SweepTables 进程内清扫（确定性 SQL，不走模型）：
//
//	hooks       once 触发完成 → archived；到期未触发 → expired
//	task_steps  孤儿步骤（任务已删，步骤还在）
//	outbox      已投递超过 7 天的残留
//
// 返回"到期未触发"的钩子名（调用方提醒：链路可能断了）。
func (m *Manager) SweepTables() (expired []string, err error) {
	expired, err = m.db.sweepDB()
	if err != nil {
		return nil, err
	}
	if len(expired) > 0 {
		if warns := m.Load(); len(warns) > 0 {
			for _, w := range warns {
				logWarn("钩子装载：%s", w)
			}
		}
		logWarn("清扫：%d 个钩子到期未触发，已归档（%s）—— 链路可能断了", len(expired), strings.Join(expired, ", "))
		if m.Notify != nil {
			m.Notify(fmt.Sprintf("【钩子到期】%s 注册后一直没被触发，已自动归档。"+
				"如果它该由脚本唤醒，检查脚本尾部有没有接 xaihi trigger；不需要了就忽略。", strings.Join(expired, ", ")))
		}
	}
	return expired, nil
}

// SweepLoop 进程内清扫循环：启动立即跑一次，之后按周期（默认每天）。
func (m *Manager) SweepLoop(ctx context.Context, every time.Duration) {
	run := func() {
		if expired, err := m.SweepTables(); err == nil && len(expired) > 0 && m.Notify != nil {
			m.Notify(fmt.Sprintf("【钩子到期】%s 注册后一直没被触发，已自动归档。"+
				"如果它该由脚本唤醒，检查脚本尾部有没有接 xaihi trigger；不需要了就忽略。", strings.Join(expired, ", ")))
		}
	}
	run()
	if every <= 0 {
		every = 24 * time.Hour
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}
