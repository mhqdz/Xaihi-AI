package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestRetryableNetErr(t *testing.T) {
	yes := []error{
		io.EOF, io.ErrUnexpectedEOF, syscall.ECONNRESET, syscall.EPIPE,
		fmt.Errorf("Post \"https://x\": EOF"),
		fmt.Errorf("read tcp: connection reset by peer"),
	}
	for _, e := range yes {
		if !retryableNetErr(e) {
			t.Errorf("应该可重试: %v", e)
		}
	}
	no := []error{nil, errors.New("invalid api key"), errors.New("context canceled")}
	for _, e := range no {
		if retryableNetErr(e) {
			t.Errorf("不该重试: %v", e)
		}
	}
}

// 5xx 会重试一次，之后成功就返回成功
func TestPostRetries5xx(t *testing.T) {
	var n int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&n, 1) == 1 {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"error":"temporarily down"}`)
			return
		}
		w.WriteHeader(200)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	c := New(up.URL, "")
	resp, err := c.post(context.Background(), map[string]string{"x": "y"}, "")
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("应该重试后拿到 200，得到 %d", resp.StatusCode)
	}
	if atomic.LoadInt32(&n) != 2 {
		t.Errorf("应该请求两次，实际 %d", n)
	}
}

// 4xx 不重试
func TestPostNoRetry4xx(t *testing.T) {
	var n int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(401)
		fmt.Fprint(w, `{"error":"bad key"}`)
	}))
	defer up.Close()
	c := New(up.URL, "k")
	resp, err := c.post(context.Background(), map[string]string{"x": "y"}, "")
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if atomic.LoadInt32(&n) != 1 {
		t.Errorf("4xx 不该重试，实际请求 %d 次", n)
	}
}

// 退避：0.5s 起、指数增长、带 ±25% 抖动
func TestRetryDelay(t *testing.T) {
	for i, base := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second} {
		for k := 0; k < 20; k++ {
			got := retryDelay(i)
			lo := time.Duration(float64(base) * 0.74)
			hi := time.Duration(float64(base) * 1.26)
			if got < lo || got > hi {
				t.Fatalf("retryDelay(%d) = %v，期望在 [%v, %v]", i, got, lo, hi)
			}
		}
	}
}

// 会话 id 必须来自请求：Client 按 profile 共享，两个会话并发时
// 放在 Client 上会互相覆盖，甚至把 A 的 id 发给 B 的请求。
func TestSessionHeaderComesFromRequest(t *testing.T) {
	var got string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Session")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	c := New(up.URL, "")
	c.SessionHeader = "X-Session"
	// 同一个 Client 连发两个不同会话的请求
	for _, id := range []string{"conv-1", "conv-2"} {
		got = ""
		_, _ = c.Stream(context.Background(), ChatRequest{Model: "m", SessionID: id}, func(Chunk) error { return nil })
		if got != id {
			t.Fatalf("会话 %s 的头应该是 %q，实际 %q", id, id, got)
		}
	}
}
