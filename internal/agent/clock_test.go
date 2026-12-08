package agent

import (
	"strings"
	"testing"
	"time"

	"xaihi/internal/config"
	"xaihi/internal/store"
)

// 稳定前缀里绝不能出现时间：它每轮都变，会让整个 KV 缓存失效。
func TestSystemPromptHasNoClock(t *testing.T) {
	a := &Agent{cfg: config.Default()}
	a.profile.System = "你是赛希。"
	c := &store.Conversation{ID: "1"}
	s1 := a.buildSystem(c, "")
	s2 := a.buildSystem(c, "")
	if s1 != s2 {
		t.Fatalf("同样的输入两次拼出不同系统提示：\n%q\n%q", s1, s2)
	}
	for _, bad := range []string{"[现在]", "[今天]", "[上次对话]"} {
		if strings.Contains(s1, bad) {
			t.Fatalf("系统提示里混进了会变的时间（%s）：\n%s", bad, s1)
		}
	}
}

// 时间走尾部注入：首次给，10 分钟内不再给，且不写进会话历史。
func TestGlobalSystemPromptComposesBeforeProfile(t *testing.T) {
	a := &Agent{cfg: config.Config{System: "全局规则"}}
	a.profile.System = "profile 规则"
	got := a.buildSystem(&store.Conversation{ID: "global-system"}, "")
	if !strings.Contains(got, "全局规则") || !strings.Contains(got, "profile 规则") {
		t.Fatalf("全局与 profile system 都应进入提示：%q", got)
	}
	if strings.Index(got, "全局规则") > strings.Index(got, "profile 规则") {
		t.Fatalf("全局 system 应在 profile system 之前：%q", got)
	}
}

func TestInjectClockThrottle(t *testing.T) {
	a := &Agent{cfg: config.Default()}
	c := &store.Conversation{ID: "conv-clock-test"}
	// 清掉包级状态，避免别的用例留下的时间戳
	clockMu.Lock()
	delete(clockAt, c.ID)
	clockMu.Unlock()

	m := a.injectClock(c)
	if m == nil {
		t.Fatal("首次应该注入")
	}
	if m.Role != "user" {
		t.Errorf("注入消息的角色应该是 user（部分上游只允许 system 在开头），得到 %q", m.Role)
	}
	if !strings.Contains(m.Content.(string), "[现在]") {
		t.Errorf("注入内容不像时间读数：%v", m.Content)
	}
	if again := a.injectClock(c); again != nil {
		t.Error("10 分钟内不该重复注入")
	}
	// 不落库：会话历史一条都没多
	if len(c.Messages) != 0 {
		t.Errorf("注入不该写进会话历史，实际多了 %d 条", len(c.Messages))
	}

	// 把上次注入时间拨到 11 分钟前 → 应该再次注入
	clockMu.Lock()
	clockAt[c.ID] = time.Now().Add(-11 * time.Minute)
	clockMu.Unlock()
	if m := a.injectClock(c); m == nil {
		t.Error("超过间隔应该重新注入")
	}
}
