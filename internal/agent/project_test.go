package agent

import (
	"strings"
	"testing"
	"unicode/utf8"

	"xaihi/internal/llm"
	"xaihi/internal/store"
)

// 发送投影必须"只依赖自身内容"：同一条消息在任何回合里都要投影成同一个结果，
// 否则前缀变化会让提示词缓存整段作废。这里直接对比两次投影。
func TestProjectToolResultDeterministic(t *testing.T) {
	long := strings.Repeat("中", 20000) + strings.Repeat("尾", 5000) + "ERROR: boom"
	a := projectToolResult(7, long)
	b := projectToolResult(7, long)
	if a != b {
		t.Fatal("同一条消息两次投影结果不同")
	}
	if !strings.Contains(a, "recall around=7") {
		t.Fatalf("投影里应告诉模型怎么取回：%s", a[len(a)-200:])
	}
	if !strings.Contains(a, "ERROR: boom") {
		t.Fatal("尾部必须保留（报错通常在最后）")
	}
	if got := utf8.RuneCountInString(a); got > pruneHeadRunes+pruneTailRunes+200 {
		t.Fatalf("投影后应有界，实际 %d 字符", got)
	}
	// 短消息不动
	short := "ok"
	if projectToolResult(1, short) != short {
		t.Fatal("短消息不应被裁剪")
	}
}

// 投影只作用于 tool 消息，user/assistant 的长内容不动。
func TestToWireProjectsOnlyToolMessages(t *testing.T) {
	longTool := strings.Repeat("x", 20000)
	longUser := strings.Repeat("y", 20000)
	msgs := []store.Message{
		{Seq: 1, Role: "user", Content: longUser},
		{Seq: 2, Role: "tool", Content: longTool},
		{Seq: 3, Role: "assistant", Content: longUser},
	}
	out, _ := toWire(msgs, nil, "")
	if out[0].Content.(string) != longUser || out[2].Content.(string) != longUser {
		t.Fatal("非 tool 消息不应被裁剪")
	}
	if out[1].Content.(string) == longTool {
		t.Fatal("tool 消息应被投影")
	}
	if !strings.HasPrefix(out[1].Content.(string), strings.Repeat("x", 100)) {
		t.Fatal("投影后应保留头部")
	}
}

// 投影后的 wire 不应因为消息"变老"而改变（位置无关）。
func TestProjectionIgnoresPosition(t *testing.T) {
	body := strings.Repeat("z", 12000)
	one := []store.Message{{Seq: 5, Role: "tool", Content: body}}
	many := []store.Message{
		{Seq: 1, Role: "user", Content: "hi"},
		{Seq: 2, Role: "assistant", Content: "hello"},
		{Seq: 3, Role: "user", Content: "again"},
		{Seq: 4, Role: "assistant", Content: "ok"},
		{Seq: 5, Role: "tool", Content: body},
	}
	a, _ := toWire(one, nil, "")
	b, _ := toWire(many, nil, "")
	if a[0].Content.(string) != b[4].Content.(string) {
		t.Fatal("投影结果与消息位置有关了 —— 会导致前缀漂移")
	}
	_ = llm.Message{}
}
