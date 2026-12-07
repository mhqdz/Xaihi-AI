package web

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"xaihi/internal/agent"
	"xaihi/internal/config"
	"xaihi/internal/hook"
	"xaihi/internal/store"
)

// newHookServer：SQLite 存储 + 假上游 + 真实的 hook.Manager（与 xaihi.db 同库，
// 这样 hook 的 convExists 能看到会话）。
func newHookServer(t *testing.T) (*Server, *store.SQLiteStore, *hook.Manager) {
	t.Helper()
	up := fakeUpstream(t)
	t.Cleanup(up.Close)
	cfg := config.Default()
	cfg.BaseURL = up.URL
	cfg.Model = "fake"
	cfg.DataDir = t.TempDir()
	st, err := store.NewSQLite(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	prof := config.Profile{Name: "test", BaseURL: up.URL, Model: "fake", Tools: []string{"bash"}}
	s := New(cfg, agent.New(cfg, st, prof), st)
	m, err := s.NewHooks(filepath.Join(cfg.DataDir, "xaihi.db"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.SetHooks(m)
	return s, st, m
}

func waitHookGone(t *testing.T, m *hook.Manager, name string, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if !m.Has(name) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("钩子 %s 没有被归档（还在：%v）", name, m.Names())
}

// F-19：绑定的会话正忙时，触发不能静默丢失 —— 退回收件箱跑完，
// once 钩子只有在这次唤醒真的落地后才归档。
func TestTriggerBusyFallsBackToInbox(t *testing.T) {
	s, st, m := newHookServer(t)
	bound := &store.Conversation{Title: "bound"}
	if err := st.Save(bound); err != nil {
		t.Fatal(err)
	}
	boundID, _ := strconv.ParseInt(bound.ID, 10, 64)
	if err := m.Add(hook.Def{Name: "once1", Mode: hook.ModeSpeak, Prompt: "被叫醒", ConvID: boundID, Once: true}); err != nil {
		t.Fatal(err)
	}

	// 占住绑定会话（模拟"正在生成中"）
	_, cancel, ok := s.beginTurn(context.Background(), bound.ID)
	if !ok {
		t.Fatal("拿不到会话锁")
	}
	defer cancel()
	defer s.endTurn(bound.ID)

	if _, err := m.Trigger(context.Background(), "once1", map[string]any{"k": "v"}); err != nil {
		t.Fatal(err)
	}
	waitHookGone(t, m, "once1", 10*time.Second)

	// 唤醒应该落在收件箱（观察会话）里，而不是凭空消失
	wid, err := s.watchConv()
	if err != nil {
		t.Fatal(err)
	}
	wc, err := st.Get(fmt.Sprint(wid))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, msg := range wc.Messages {
		if strings.Contains(msg.Content, "[触发器 once1]") || strings.Contains(msg.Content, "被叫醒") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("收件箱没收到这次唤醒: %+v", wc.Messages)
	}
}

// F-19：绑定会话和收件箱都忙时，错误必须回到 hook.Run：
// once 钩子不能被归档，而且 OnError 要有日志。
func TestTriggerBusyBothFailsKeepsHook(t *testing.T) {
	s, st, m := newHookServer(t)
	bound := &store.Conversation{Title: "bound"}
	if err := st.Save(bound); err != nil {
		t.Fatal(err)
	}
	boundID, _ := strconv.ParseInt(bound.ID, 10, 64)
	if err := m.Add(hook.Def{Name: "once2", Mode: hook.ModeSpeak, Prompt: "被叫醒", ConvID: boundID, Once: true}); err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	m.OnError(func(name string, err error) { errCh <- err })

	// 收件箱先建好，然后把两个会话都占住
	wid, err := s.watchConv()
	if err != nil {
		t.Fatal(err)
	}
	_, cancel1, ok1 := s.beginTurn(context.Background(), bound.ID)
	_, cancel2, ok2 := s.beginTurn(context.Background(), fmt.Sprint(wid))
	if !ok1 || !ok2 {
		t.Fatal("拿不到会话锁")
	}
	defer cancel1()
	defer cancel2()
	defer s.endTurn(bound.ID)
	defer s.endTurn(fmt.Sprint(wid))

	if _, err := m.Trigger(context.Background(), "once2", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errCh:
		if !strings.Contains(err.Error(), "正在生成中") {
			t.Fatalf("错误应是会话忙，得到 %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("失败没有被上报（OnError 没被调用）")
	}
	if !m.Has("once2") {
		t.Fatal("失败的 once 钩子不该被归档")
	}
}
