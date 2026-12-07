package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"xaihi/internal/config"
	"xaihi/internal/store"
)

// F-16-1：工具参数不是合法 JSON 时不执行工具，把解析错误作为工具结果交回模型。
func TestMalformedToolArgsNotExecuted(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "pwned")

	var round int32
	var toolResult string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		if atomic.AddInt32(&round, 1) == 1 {
			// 少了右括号：JSON 解析会失败，但里面的 command 是能创建文件的
			args := `{"command":"touch ` + marker + `"`
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"bash\",\"arguments\":%s}}]}}]}\n\n", strconv.Quote(args))
		} else {
			for _, m := range body.Messages {
				if m.Role == "tool" {
					toolResult = m.Content
				}
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"改好了\"}}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	st, err := store.NewSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prof := config.Profile{Name: "t", BaseURL: up.URL, Model: "m", MaxPromptTokens: 100000, Tools: []string{"bash"}}
	a := New(config.Config{BaseURL: up.URL, Model: "m"}, st, prof)
	c := &store.Conversation{Title: "t"}
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	if err := a.SendWithTools(context.Background(), NewTurn(c), "试试", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("参数不是合法 JSON 时不应该执行工具（文件被创建了）")
	}
	if !strings.Contains(toolResult, "参数不是合法 JSON") {
		t.Fatalf("解析错误应该作为工具结果交回模型，实际 %q", toolResult)
	}
}
