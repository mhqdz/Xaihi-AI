package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"xaihi/internal/agent"
	"xaihi/internal/config"
	"xaihi/internal/store"
)

// fakeUpstream：一个假模型。第一轮返回 bash 的 tool_call，第二轮返回最终文本。
func fakeUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	round := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		flusher, _ := w.(http.Flusher)
		if !hasTool && round == 0 {
			round++
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"echo hi\\\"}\"}}]}}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"工具说 hi\"}}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}))
}

func newTestServer(t *testing.T) (*Server, *store.JSONStore, *config.Config) {
	t.Helper()
	up := fakeUpstream(t)
	t.Cleanup(up.Close)
	cfg := config.Default()
	cfg.BaseURL = up.URL
	cfg.Model = "fake"
	cfg.DataDir = t.TempDir()
	st, err := store.NewJSON(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	prof := config.Profile{Name: "test", BaseURL: up.URL, Model: "fake", Tools: []string{"bash"}}
	a := agent.New(cfg, st, prof)
	return New(cfg, a, st), st, &cfg
}

// jsonReq：写请求统一走这里。requireJSONBody 中间件要求带 body 的 PUT/POST
// 声明 application/json（挡 CSRF 的简单请求），真实客户端都带，测试也得带。
func jsonReq(method, path, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func TestHealth(t *testing.T) {
	s, _, _ := newTestServer(t)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/health", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("health: %d %s", rec.Code, rec.Body.String())
	}
}

func TestChatSSEWithToolLoop(t *testing.T) {
	s, st, _ := newTestServer(t)
	req := jsonReq("POST", "/api/chat", `{"text":"跑一下 echo hi","profile":"test"}`)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"event: meta", "event: tool", "event: delta", "event: done"} {
		if !strings.Contains(body, want) {
			t.Fatalf("SSE 缺 %q:\n%s", want, body)
		}
	}
	if !strings.Contains(body, "工具说 hi") {
		t.Fatalf("最终回答缺失:\n%s", body)
	}
	// 会话应已落盘：user + assistant(tool_calls) + tool + assistant
	list, _ := st.List()
	if len(list) != 1 {
		t.Fatalf("应有一个会话，得到 %d", len(list))
	}
	roles := []string{}
	for _, m := range list[0].Messages {
		roles = append(roles, m.Role)
	}
	if strings.Join(roles, ",") != "user,assistant,tool,assistant" {
		t.Fatalf("消息序列不对: %v", roles)
	}
}

func TestConvsAndConvDetail(t *testing.T) {
	s, st, _ := newTestServer(t)
	c := &store.Conversation{ID: "c1", Title: "标题"}
	c.Messages = append(c.Messages, store.Message{Role: "user", Content: "hi"})
	_ = st.Save(c)

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/convs", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "c1") {
		t.Fatalf("convs: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/conv/c1", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "标题") {
		t.Fatalf("conv detail: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/conv/nope", nil))
	if rec.Code != 404 {
		t.Fatalf("不存在的会话应 404，得到 %d", rec.Code)
	}
}

func TestProfilesCRUD(t *testing.T) {
	s, _, _ := newTestServer(t)
	_ = t.TempDir()
	// 用一个临时 profiles 文件隔离
	t.Setenv("XAIHI_PROFILES", t.TempDir()+"/profiles.json")

	body := `{"name":"p1","base_url":"http://x","model":"m","context_window":8192,"input":["text"]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonReq("POST", "/api/profiles", body))
	if rec.Code != 200 {
		t.Fatalf("创建: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/api/profiles/p1", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "p1") {
		t.Fatalf("读取: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("DELETE", "/api/profiles/p1", nil))
	if rec.Code != 200 {
		t.Fatalf("删除: %d %s", rec.Code, rec.Body.String())
	}
	// 非法 effort 应 400
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonReq("POST", "/api/profiles",
		`{"name":"bad","base_url":"u","model":"m","reasoning_effort":"ultra"}`))
	if rec.Code != 400 {
		t.Fatalf("非法 effort 应 400，得到 %d", rec.Code)
	}
}

func TestChatStreamIsIncremental(t *testing.T) {
	s, _, _ := newTestServer(t)
	// 用真实 listener 验证"边生成边到"，而不是一次性吐出
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/api/chat", strings.NewReader(`{"text":"hi","profile":"test"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	gotEvent := false
	deadline := time.Now().Add(30 * time.Second)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "event: ") {
			gotEvent = true
			break
		}
		if time.Now().After(deadline) {
			break
		}
	}
	if !gotEvent {
		t.Fatal("没收到任何 SSE 事件")
	}
}

// 用户贴图：/api/chat 要接受 images，把它挂到 user 消息上，
// 并让上游真的收到 image_url 片段（否则模型看不到图，等于白贴）。
func TestChatSendsUserImages(t *testing.T) {
	var got struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"看到了\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	cfg := config.Default()
	cfg.BaseURL = up.URL
	cfg.Model = "fake"
	cfg.DataDir = t.TempDir()
	st, err := store.NewJSON(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	prof := config.Profile{Name: "test", BaseURL: up.URL, Model: "fake", Input: []string{"text", "image"}}
	s := New(cfg, agent.New(cfg, st, prof), st)

	img := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=="
	body, _ := json.Marshal(map[string]any{"text": "看看这张图", "images": []string{img}})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonReq("POST", "/api/chat", string(body)))
	if rec.Code != 200 {
		t.Fatalf("chat: %d %s", rec.Code, rec.Body.String())
	}

	// 上游收到的 user 消息应该是多模态数组，带 image_url
	found := false
	for _, m := range got.Messages {
		if m.Role != "user" {
			continue
		}
		if strings.Contains(string(m.Content), "image_url") && strings.Contains(string(m.Content), img) {
			found = true
		}
	}
	if !found {
		t.Fatalf("上游没收到图片；user 消息 = %s", dumpUserMsgs(got.Messages))
	}

	// 落盘的 user 消息也要带 images（刷新后还能看到）
	list, _ := st.List()
	if len(list) != 1 || len(list[0].Messages) == 0 {
		t.Fatalf("会话没落盘: %+v", list)
	}
	um := list[0].Messages[0]
	if um.Role != "user" || len(um.Images) != 1 || um.Images[0] != img {
		t.Fatalf("user 消息的 images 没存: %+v", um)
	}
}

// 只有图、没有文字也要能发
func TestChatAllowsImageOnly(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"收到\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	cfg := config.Default()
	cfg.BaseURL = up.URL
	cfg.Model = "fake"
	cfg.DataDir = t.TempDir()
	st, _ := store.NewJSON(cfg.DataDir)
	prof := config.Profile{Name: "test", BaseURL: up.URL, Model: "fake", Input: []string{"text", "image"}}
	s := New(cfg, agent.New(cfg, st, prof), st)

	body, _ := json.Marshal(map[string]any{"images": []string{"data:image/png;base64,iVBORw0KGgo="}})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonReq("POST", "/api/chat", string(body)))
	if rec.Code != 200 {
		t.Fatalf("只有图应该也能发: %d %s", rec.Code, rec.Body.String())
	}
}

func dumpUserMsgs(ms []struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}) string {
	var b strings.Builder
	for _, m := range ms {
		if m.Role == "user" {
			b.WriteString(string(m.Content))
			b.WriteString("\n")
		}
	}
	return b.String()
}

// profile 声明只收文字时，带图请求要被明确拒绝（而不是发给上游再报难懂的错）
func TestChatRejectsImagesForTextOnlyProfile(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("不该走到上游：文字模型收到图片请求")
		w.WriteHeader(500)
	}))
	defer up.Close()
	cfg := config.Default()
	cfg.BaseURL = up.URL
	cfg.Model = "fake"
	cfg.DataDir = t.TempDir()
	st, _ := store.NewJSON(cfg.DataDir)
	prof := config.Profile{Name: "test", BaseURL: up.URL, Model: "fake", Input: []string{"text"}}
	s := New(cfg, agent.New(cfg, st, prof), st)

	body, _ := json.Marshal(map[string]any{"text": "看图", "images": []string{"data:image/png;base64,AA=="}})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonReq("POST", "/api/chat", string(body)))
	if rec.Code != 200 { // SSE 建立后 errors 走事件流
		t.Fatalf("应该建流后报错: %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "不支持图片输入") {
		t.Fatalf("应该给出清楚的错误: %s", rec.Body.String())
	}
}

// Agent 按 profile 缓存：同一个 profile 复用同一个实例，改了配置就换新的。
// 这样每请求不再重读人格/重跑记忆迁移检查，并发请求也不会互相改写共享实例。
func TestAgentForCachesByProfile(t *testing.T) {
	s, _, _ := newTestServer(t)
	p := config.Profile{Name: "cachetest", Model: "m1", Tools: []string{"bash"}}
	a1 := s.agentFor(p)
	a2 := s.agentFor(p)
	if a1 != a2 {
		t.Fatal("同一 profile 应该复用同一个 Agent")
	}
	// 换模型 = 指纹变了 → 必须重建，否则改完设置要重启才生效
	p2 := p
	p2.Model = "m2"
	if s.agentFor(p2) == a1 {
		t.Fatal("profile 变了应该重建 Agent")
	}
	// 不同 profile 名字互不影响
	other := config.Profile{Name: "cachetest2", Model: "m1", Tools: []string{"bash"}}
	if s.agentFor(other) == a1 {
		t.Fatal("不同 profile 不该共用同一个 Agent")
	}
}

// F-2：插件改名的 original_name 是路径拼接 + os.Remove 的输入，
// 越界值必须在 HTTP 层就 400，且不能动 tools.d 外面的文件。
func TestPluginSaveRejectsTraversal(t *testing.T) {
	s, _, _ := newTestServer(t)
	dir := t.TempDir()
	t.Setenv("XAIHI_DATA_DIR", dir)
	outside := filepath.Join(dir, "profiles.json")
	if err := os.WriteFile(outside, []byte(`{"keep":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"safe","originalName":"../profiles","command":["bash","-c","echo 1"]}`
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonReq("PUT", "/api/plugins", body))
	if rec.Code != 400 {
		t.Fatalf("越界 originalName 应 400，得到 %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("tools.d 外的文件被删了: %v", err)
	}
}

// F-6：outbox 投递（runTurn）与前台聊天必须共用会话互斥。
// 前台占着会话时 runTurn 直接报错（outbox 保持 pending），结束后才能跑。
func TestRunTurnSharesConvMutex(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			started <- struct{}{}
			<-release
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	cfg := config.Default()
	cfg.BaseURL = up.URL
	cfg.Model = "fake"
	cfg.DataDir = t.TempDir()
	st, err := store.NewJSON(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	prof := config.Profile{Name: "test", BaseURL: up.URL, Model: "fake"}
	s := New(cfg, agent.New(cfg, st, prof), st)

	c := &store.Conversation{ID: st.NextID(), Title: "p"}
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	convID, _ := strconv.ParseInt(c.ID, 10, 64)

	chatDone := make(chan struct{})
	go func() {
		defer close(chatDone)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, jsonReq("POST", "/api/chat", `{"conv_id":"`+c.ID+`","text":"第一轮"}`))
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("聊天请求没到上游")
	}
	// 聊天正占着会话：runTurn 必须被拒，而且不能往会话里追加消息
	before := len(msgsOf(t, st, c.ID))
	if err := s.runTurn(context.Background(), convID, "outbox", "handoff"); err == nil {
		t.Fatal("同一会话并发 runTurn 应被拒")
	}
	if after := len(msgsOf(t, st, c.ID)); after != before {
		t.Fatalf("被拒的 runTurn 不该写会话: %d → %d", before, after)
	}

	close(release)
	select {
	case <-chatDone:
	case <-time.After(10 * time.Second):
		t.Fatal("聊天没有结束")
	}
	// 锁已释放：runTurn 应该能跑
	if err := s.runTurn(context.Background(), convID, "outbox", "handoff"); err != nil {
		t.Fatalf("锁释放后 runTurn 应该成功: %v", err)
	}
}

func msgsOf(t *testing.T, st *store.JSONStore, id string) []store.Message {
	t.Helper()
	c, err := st.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return c.Messages
}

// F-9：请求不带 profile 时，要回落到会话记录里的 profile，而不是服务默认。
func TestChatFallsBackToConvProfile(t *testing.T) {
	var mu sync.Mutex
	var models []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		models = append(models, body.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	cfg := config.Default()
	cfg.BaseURL = up.URL
	cfg.Model = "fake"
	cfg.DataDir = t.TempDir()
	t.Setenv("XAIHI_PROFILES", filepath.Join(t.TempDir(), "profiles.json"))
	st, err := store.NewJSON(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	prof := config.Profile{Name: "test", BaseURL: up.URL, Model: "fake"}
	s := New(cfg, agent.New(cfg, st, prof), st)
	if err := config.UpsertProfile(config.Profile{Name: "a", BaseURL: up.URL, Model: "model-a",
		ContextWindow: 8192, Input: []string{"text"}}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonReq("POST", "/api/chat", `{"text":"一","profile":"a"}`))
	convID := convIDFromSSE(rec.Body.String())
	if convID == "" {
		t.Fatalf("没有拿到 conv_id: %s", rec.Body.String())
	}
	c, err := st.Get(convID)
	if err != nil || c.Profile != "a" {
		t.Fatalf("首轮应把 profile 记进会话: %+v %v", c, err)
	}

	// 第二轮省略 profile
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, jsonReq("POST", "/api/chat", `{"conv_id":"`+convID+`","text":"二"}`))

	mu.Lock()
	got := append([]string{}, models...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("上游应收到两次请求，实际 %v", got)
	}
	if got[0] != "model-a" || got[1] != "model-a" {
		t.Fatalf("第二轮应沿用会话记录的 profile（model-a），实际 %v", got)
	}
}

func convIDFromSSE(body string) string {
	for _, block := range strings.Split(body, "\n\n") {
		if !strings.Contains(block, "event: meta") {
			continue
		}
		for _, line := range strings.Split(block, "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var m map[string]string
			if json.Unmarshal([]byte(line[6:]), &m) == nil {
				return m["conv_id"]
			}
		}
	}
	return ""
}

// F-10：Agent 缓存指纹要覆盖人格文件（以前只看 profile JSON，改人格不生效）。
func TestAgentCacheInvalidatesOnPersonaChange(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XAIHI_DATA_DIR", dir)
	s, _, _ := newTestServer(t)

	if err := os.MkdirAll(config.PersonasDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	personaPath := filepath.Join(config.PersonasDir(), "p.md")
	if err := os.WriteFile(personaPath, []byte("第一版人格"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := config.Profile{Name: "pc", Model: "m", Persona: "p"}
	a1 := s.agentFor(p)
	if s.agentFor(p) != a1 {
		t.Fatal("没改任何东西时不该重建 Agent")
	}
	if !strings.Contains(a1.Profile().System, "第一版人格") {
		t.Fatalf("Agent 应该读到人格: %q", a1.Profile().System)
	}

	if err := os.WriteFile(personaPath, []byte("第二版人格"), 0o644); err != nil {
		t.Fatal(err)
	}
	a2 := s.agentFor(p)
	if a2 == a1 {
		t.Fatal("人格文件改了应该重建 Agent")
	}
	if !strings.Contains(a2.Profile().System, "第二版人格") {
		t.Fatalf("重建后应该读到新人格: %q", a2.Profile().System)
	}

	// 服务级地址变了也要重建（profile JSON 没变，但请求目标变了）
	old := s.cfg.BaseURL
	s.cfg.BaseURL = old + "/other"
	if s.agentFor(p) == a2 {
		t.Fatal("服务 BaseURL 变了应该重建 Agent")
	}
	s.cfg.BaseURL = old
}
