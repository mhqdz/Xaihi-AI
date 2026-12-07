package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"xaihi/internal/agent"
	"xaihi/internal/config"
	"xaihi/internal/store"
)

func newHandoffServer(t *testing.T) (*Server, *store.SQLiteStore) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.NewSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{DataDir: dir, BaseURL: "http://127.0.0.1:1/v1", Model: "m"}
	prof := config.Profile{Name: "test", BaseURL: cfg.BaseURL, Model: "m"}
	a := agent.New(cfg, st, prof)
	s := New(cfg, a, st)
	if err := s.InitHandoff(dir); err != nil {
		t.Fatal(err)
	}
	return s, st
}

func TestWakeAuth(t *testing.T) {
	s, st := newHandoffServer(t)
	c := &store.Conversation{Title: "p"}
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	body, _ := json.Marshal(map[string]string{"conv_id": c.ID, "text": "后台任务完成"})

	req := jsonReq("POST", "/api/wake", string(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatalf("没有 token 应该 401，得到 %d", w.Code)
	}

	tok := s.wakeToken()
	req = jsonReq("POST", "/api/wake", string(body))
	req.Header.Set("X-Agentd-Token", tok)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("带 token 应该 200，得到 %d: %s", w.Code, w.Body.String())
	}
	obs, _ := st.OutboxForConv(1, 10)
	if len(obs) != 1 || obs[0].Status != "pending" || obs[0].Origin != "system" {
		t.Fatalf("outbox 不对: %+v", obs)
	}
}

func TestTasksEndpoint(t *testing.T) {
	s, st := newHandoffServer(t)
	c := &store.Conversation{Title: "p"}
	_ = st.Save(c)
	tid, _ := st.CreateTask("k", 1, "")
	_ = st.AddStep(tid, store.TaskStep{Seq: 1, Kind: "run", Cmd: "echo hi", Status: "ok"})
	h := s.Handler()
	req := httptest.NewRequest("GET", "/api/tasks", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("列表 200? %d", w.Code)
	}
	var out struct {
		Tasks []store.Task `json:"tasks"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Tasks) != 1 || out.Tasks[0].Kind != "k" {
		t.Fatalf("任务列表不对: %s", w.Body.String())
	}
	req = httptest.NewRequest("GET", "/api/tasks/"+toStr(tid), nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("echo hi")) {
		t.Fatalf("详情不对: %d %s", w.Code, w.Body.String())
	}
}

func TestWaketokenFile(t *testing.T) {
	s, _ := newHandoffServer(t)
	tok := s.wakeToken()
	if len(tok) < 8 {
		t.Fatalf("token 太短: %q", tok)
	}
	home, _ := os.UserHomeDir()
	b, err := os.ReadFile(filepath.Join(home, ".data", "xaihi", "wake.token"))
	if err != nil || len(b) == 0 {
		t.Fatalf("token 文件没写: %v", err)
	}
}

func toStr(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// F-3：子会话调 handoff_fail 后，任务必须真的失败，回报不能是成功文案。
func TestHandoffFailMarksTaskFailed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XAIHI_DATA_DIR", dir)
	t.Setenv("XAIHI_PROFILES", filepath.Join(dir, "profiles.json"))

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		hasTool := false
		for _, m := range body.Messages {
			if m.Role == "tool" {
				hasTool = true
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		if !hasTool {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"f1\",\"function\":{\"name\":\"handoff_fail\",\"arguments\":\"{\\\"reason\\\":\\\"磁盘满了\\\",\\\"evidence\\\":\\\"df 输出\\\"}\"}}]}}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"已汇报失败\"}}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	if err := config.UpsertProfile(config.Profile{Name: "9-exec", BaseURL: up.URL, Model: "m",
		ContextWindow: 8192, Input: []string{"text"}}); err != nil {
		t.Fatal(err)
	}
	st, err := store.NewSQLite(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{DataDir: dir, BaseURL: up.URL, Model: "m"}
	prof, _ := config.GetProfile("9-exec")
	s := New(cfg, agent.New(cfg, st, prof), st)
	if err := s.InitHandoff(dir); err != nil {
		t.Fatal(err)
	}

	tasksDir := config.DataPath("tasks.d")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	recipe := `{"kind":"smoke","profile":"9-exec","max_rounds":3,"steps":[{"run":"spawn","spawn":true}]}`
	if err := os.WriteFile(filepath.Join(tasksDir, "smoke.json"), []byte(recipe), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.ho.Load(); err != nil {
		t.Fatal(err)
	}

	parent := &store.Conversation{Title: "p"}
	if err := st.Save(parent); err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.ParseInt(parent.ID, 10, 64)
	tid, err := s.ho.Dispatch(pid, "smoke", map[string]any{"goal": "让它失败"})
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(15 * time.Second)
	var task *store.Task
	for {
		task, err = st.GetTask(tid)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("任务一直没结束: %+v", task)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if task.Status != "failed" {
		t.Fatalf("handoff_fail 后任务应为 failed，得到 %s（error=%q）", task.Status, task.Error)
	}
	if !strings.Contains(task.Error, "磁盘满了") {
		t.Fatalf("失败原因没带出来: %q", task.Error)
	}
	obs, _ := st.OutboxForConv(pid, 10)
	if len(obs) == 0 {
		t.Fatal("没有生成任务回报")
	}
	if strings.Contains(obs[0].Text, "· 成功") || !strings.Contains(obs[0].Text, "失败") {
		t.Fatalf("回报不该是成功文案: %s", obs[0].Text)
	}
}

// F-5：cancel/restore 有副作用，GET 必须 405；列表/详情仍然 GET。
func TestTaskCancelRestorePostOnly(t *testing.T) {
	s, st := newHandoffServer(t)
	tid, err := st.CreateTask("k", 1, "")
	if err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	for _, act := range []string{"cancel", "restore"} {
		path := "/api/tasks/" + toStr(tid) + "/" + act
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 405 {
			t.Fatalf("GET %s 应 405，得到 %d: %s", path, w.Code, w.Body.String())
		}
		// POST 仍然放行（任务没在运行 → 业务层 400，而不是 405）
		w = httptest.NewRecorder()
		h.ServeHTTP(w, jsonReq("POST", path, ""))
		if w.Code == 405 {
			t.Fatalf("POST %s 不该被方法拦下: %s", path, w.Body.String())
		}
	}
	// 列表/详情保持 GET
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/api/tasks/"+toStr(tid), nil))
	if w.Code != 200 {
		t.Fatalf("GET 详情应 200，得到 %d", w.Code)
	}
}
