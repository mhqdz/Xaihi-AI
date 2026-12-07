package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// F-11：用量统计属于这一次请求，共享 Client 上并发两个请求不能互相污染。
func TestStatsNotSharedAcrossConcurrentRequests(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// 让 m1 慢一点，保证两个请求在时间上重叠
		if body.Model == "m1" {
			time.Sleep(50 * time.Millisecond)
		}
		prompt := 100
		if body.Model == "m2" {
			prompt = 200
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":10,\"prompt_tokens_details\":{\"cached_tokens\":5}}}\n\n", prompt)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	c := New(up.URL, "")
	var s1, s2 Stats
	var e1, e2 error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		var calls []ToolCall
		s1, e1 = c.StreamWithTools(context.Background(), ChatRequest{Model: "m1"}, nil, &calls)
	}()
	go func() {
		defer wg.Done()
		var calls []ToolCall
		s2, e2 = c.StreamWithTools(context.Background(), ChatRequest{Model: "m2"}, nil, &calls)
	}()
	wg.Wait()
	if e1 != nil || e2 != nil {
		t.Fatalf("请求出错: %v / %v", e1, e2)
	}
	if s1.PromptTokens != 100 || s2.PromptTokens != 200 {
		t.Fatalf("两个请求的 stats 串台了: m1=%+v m2=%+v", s1, s2)
	}
}

// F-11：同一请求内以最后一次上报为准 —— cached 从非零变成"没报"时要归零，
// 不能保留旧值（以前 setStats 只覆盖非零字段）。
func TestStatsOverallOverwrite(t *testing.T) {
	srv := sseServer(
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"prompt_tokens_details\":{\"cached_tokens\":7}}}\n\n",
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6}}\n\n",
		"data: [DONE]\n\n",
	)
	defer srv.Close()
	c := New(srv.URL, "")
	st, err := c.Stream(context.Background(), ChatRequest{Model: "m"}, func(Chunk) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if st.PromptTokens != 12 || st.CompletionTokens != 6 {
		t.Fatalf("应取最后一次上报: %+v", st)
	}
	if st.CachedTokens != 0 {
		t.Fatalf("cached 应被整体覆盖为 0，实际 %d", st.CachedTokens)
	}
}

// F-16-2：没见到 [DONE] 就 EOF，说明上游发了一半就断了，不能当正常完成。
func TestStreamEOFWithoutDoneIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"半\"}}]}\n\n")
		// 故意不发 [DONE]
	}))
	defer srv.Close()
	c := New(srv.URL, "")
	if _, err := c.Stream(context.Background(), ChatRequest{Model: "m"}, func(Chunk) error { return nil }); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Stream 应返回 io.ErrUnexpectedEOF，得到 %v", err)
	}
	var calls []ToolCall
	if _, err := c.StreamWithTools(context.Background(), ChatRequest{Model: "m"}, nil, &calls); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("StreamWithTools 应返回 io.ErrUnexpectedEOF，得到 %v", err)
	}
}
