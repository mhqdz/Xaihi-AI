package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"xaihi/internal/config"
	"xaihi/internal/store"
)

// fakeSummaryUpstream：stream=false 的请求算摘要调用；stream=true 的算主循环。
// 主循环第一轮返回 bash 的 tool_call，第二轮返回最终文本。
func fakeSummaryUpstream(t *testing.T, summaryCalls, mainCalls *int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !body.Stream {
			atomic.AddInt32(summaryCalls, 1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"content":"摘要内容"}}]}`)
			return
		}
		atomic.AddInt32(mainCalls, 1)
		hasTool := false
		for _, m := range body.Messages {
			if m.Role == "tool" {
				hasTool = true
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		if !hasTool {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"echo hi\\\"}\"}}]}}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"完成\"}}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

// longConv：建一个超过压缩阈值的会话（20 条 × 400 字 = 8000 字）。
func longConv(t *testing.T, st *store.SQLiteStore) *store.Conversation {
	t.Helper()
	c := &store.Conversation{Title: "长会话"}
	for i := 0; i < 20; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		c.Messages = append(c.Messages, store.Message{Role: role, Content: strings.Repeat("x", 400)})
	}
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	return c
}

// F-7：一个回合（哪怕跑多轮工具）最多摘要一次。
func TestSummarizeOncePerTurn(t *testing.T) {
	var summaryCalls, mainCalls int32
	up := fakeSummaryUpstream(t, &summaryCalls, &mainCalls)
	defer up.Close()

	st, err := store.NewSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prof := config.Profile{Name: "t", BaseURL: up.URL, Model: "m",
		MaxPromptTokens: 1000, CompactPct: 80, KeepMessages: 2, Tools: []string{"bash"}}
	a := New(config.Config{BaseURL: up.URL, Model: "m", KeepMessages: 2}, st, prof)
	c := longConv(t, st)

	// 清掉包级 surface 缓存，避免别的用例留下的状态干扰
	surfaceMu.Lock()
	surfaceCacheMap = map[string]*surfaceCache{}
	surfaceMu.Unlock()

	if err := a.SendWithTools(context.Background(), NewTurn(c), "继续", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&summaryCalls); got != 1 {
		t.Fatalf("一个回合最多摘要一次，实际调用 %d 次", got)
	}
	if mainCalls < 2 {
		t.Fatalf("主循环应该跑了两轮（工具轮 + 收尾），实际 %d", mainCalls)
	}
	if c.SummaryUpto == 0 {
		t.Fatal("SummaryUpto 没写")
	}
}

// F-7：SummaryUpto 之后新增的内容太少时，不再触发摘要。
func TestSummarizeSkipsWhenLittleNew(t *testing.T) {
	var summaryCalls, mainCalls int32
	up := fakeSummaryUpstream(t, &summaryCalls, &mainCalls)
	defer up.Close()

	st, err := store.NewSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prof := config.Profile{Name: "t", BaseURL: up.URL, Model: "m",
		MaxPromptTokens: 1000, CompactPct: 80, KeepMessages: 1}
	a := New(config.Config{BaseURL: up.URL, Model: "m", KeepMessages: 1}, st, prof)
	c := longConv(t, st)

	if err := a.maybeSummarize(context.Background(), c, 1, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&summaryCalls); got != 1 {
		t.Fatalf("第一次应该摘要一次，实际 %d", got)
	}
	upto := c.SummaryUpto
	if upto == 0 {
		t.Fatal("SummaryUpto 没写")
	}

	// 只追加 100 字的新内容（远小于 compactAt/8）
	for i := 0; i < 3; i++ {
		role := "user"
		if i == 1 {
			role = "assistant"
		}
		c.Messages = append(c.Messages, store.Message{Role: role, Content: strings.Repeat("y", 50)})
	}
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	if err := a.maybeSummarize(context.Background(), c, 1, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&summaryCalls); got != 1 {
		t.Fatalf("新增太少时不该再调摘要模型，实际 %d 次", got)
	}
	if c.SummaryUpto != upto {
		t.Fatalf("没摘要就不该推进 SummaryUpto：%d → %d", upto, c.SummaryUpto)
	}
}

// 已被摘要覆盖的历史不再发送：那段的替身就是摘要本身。
// 曾经这里把摘要当"额外一条消息"插进去、历史照发，结果是摘要白花钱、
// 每轮前缀被撑大、跨回合必然重新 prefill（conv 1500 实测多发了 8 万 token）。
func TestSurfaceSkipsSummarizedHistory(t *testing.T) {
	st, err := store.NewSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := &store.Conversation{Title: "s"}
	for i := 0; i < 6; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		c.Messages = append(c.Messages, store.Message{Role: role, Content: fmt.Sprintf("MSG-%d", i+1)})
	}
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	// 前 4 条已被摘要覆盖
	c.Summary = "旧内容摘要"
	c.SummaryUpto = c.Messages[3].Seq
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}

	prof := config.Profile{Name: "p", MaxPromptTokens: 100000, CompactPct: 80, KeepMessages: 2}
	a := New(config.Config{KeepMessages: 2}, st, prof)

	surfaceMu.Lock()
	surfaceCacheMap = map[string]*surfaceCache{}
	surfaceMu.Unlock()

	msgs, _ := a.buildSurface(c, nil, 2)
	seen := map[string]bool{}
	for _, m := range msgs {
		if s, ok := m.Content.(string); ok {
			seen[s] = true
		}
	}
	for i := 1; i <= 4; i++ {
		if seen[fmt.Sprintf("MSG-%d", i)] {
			t.Fatalf("MSG-%d 已被摘要覆盖，不该再发", i)
		}
	}
	for i := 5; i <= 6; i++ {
		if !seen[fmt.Sprintf("MSG-%d", i)] {
			t.Fatalf("MSG-%d 在摘要之后，必须发送", i)
		}
	}
}
