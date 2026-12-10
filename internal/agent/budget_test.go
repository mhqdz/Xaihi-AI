package agent

import (
	"strings"
	"testing"

	"xaihi/internal/config"
	"xaihi/internal/llm"
	"xaihi/internal/store"
)

// 预算与压力的口径测试。
//
// 目的不是测"算法对不对"（那由实现决定），而是锁住三条不变量：
//   1. pressureOfWire（真正发出去的那份）与 pressureOfConv（还没拼装的那份）**同一个数**；
//   2. 加一条消息，压力只增不减；
//   3. 工具 schema / tool_calls 参数 / 图片都被计入，不许漏项。
//
// 这三条一旦破了，摘要触发、裁剪、界面、兜底闸就又会各说各话。

func testAgent(t *testing.T, maxPrompt int, window int) (*Agent, *store.Conversation) {
	t.Helper()
	st, err := store.NewSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prof := config.Profile{Name: "t", MaxPromptTokens: maxPrompt, ContextWindow: window, MaxTokensOut: 1024}
	a := New(config.Config{}, st, prof)
	c := &store.Conversation{Title: "口径"}
	for i := 0; i < 6; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		c.Messages = append(c.Messages, store.Message{Role: role, Content: strings.Repeat("字", 100)})
	}
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	return a, c
}

func TestBudgetMath(t *testing.T) {
	a, c := testAgent(t, 0, 100000)
	bd := a.budgetOf(c)
	if bd.Input != bd.Window-bd.Output-bd.Safety {
		t.Fatalf("B 必须等于 W−O−S：W=%d O=%d S=%d B=%d", bd.Window, bd.Output, bd.Safety, bd.Input)
	}
	if bd.Threshold != bd.Input*a.CompactPct()/100 {
		t.Fatalf("T 必须是 B×%d%%：B=%d T=%d", a.CompactPct(), bd.Input, bd.Threshold)
	}
	if bd.Safety < minSafetyTokens {
		t.Fatalf("安全余量不得低于下限：%d", bd.Safety)
	}

	// 显式给了 max_prompt_tokens：它就是预算，不再另扣余量
	a2, c2 := testAgent(t, 50000, 0)
	bd2 := a2.budgetOf(c2)
	if bd2.Input != 50000 || bd2.Safety != 0 {
		t.Fatalf("显式输入上限应原样作为预算：%+v", bd2)
	}
}

// 两种派生方式必须给出同一个数。
func TestPressureWireAndConvAgree(t *testing.T) {
	a, c := testAgent(t, 0, 100000)
	ratio := a.ratioOf(c)
	sys := a.buildSystem(c, "")
	specs := []map[string]any{{"type": "function", "function": map[string]any{"name": "bash"}}}

	pc := a.pressureOfConv(c, sys, specs)

	// 拼一份和真正发送一致的 wire：system（非空才有）+ 摘要 + 正文
	c.Summary = "旧摘要"
	wire := make([]llm.Message, 0, len(c.Messages)+2)
	if sys != "" {
		wire = append(wire, llm.Message{Role: "system", Content: sys})
	}
	wire = append(wire, llm.Message{Role: "user", Content: "[更早对话的摘要]\n旧摘要"})
	for _, m := range c.Messages {
		wire = append(wire, llm.Message{Role: m.Role, Content: m.Content, Reasoning: m.Reasoning,
			ToolCalls: m.ToolCalls})
	}
	pc = a.pressureOfConv(c, sys, specs)
	pw := a.pressureOfWire(wire, specs, ratio)
	splitSystemCheckpoint(&pw, sys, c.Summary, ratio)

	if pc.Total != pw.Total {
		t.Fatalf("两种口径必须相等：conv=%d(wire=%d)  %+v vs %+v", pc.Total, pw.Total, pc, pw)
	}
	for _, f := range []struct {
		name string
		a, b int
	}{
		{"system", pc.System, pw.System},
		{"checkpoint", pc.Checkpoint, pw.Checkpoint},
		{"tools", pc.Tools, pw.Tools},
		{"messages", pc.Messages, pw.Messages},
	} {
		if f.a != f.b {
			t.Fatalf("%s 分项不一致：conv=%d wire=%d", f.name, f.a, f.b)
		}
	}
}

// 单调性：加一条消息，压力不许变小。
func TestPressureMonotonic(t *testing.T) {
	a, c := testAgent(t, 0, 100000)
	specs := []map[string]any{{"type": "function"}}
	prev := a.pressureOfConv(c, "", specs).Total
	for i := 0; i < 5; i++ {
		c.Messages = append(c.Messages, store.Message{Role: "assistant", Content: strings.Repeat("x", 50)})
		got := a.pressureOfConv(c, "", specs).Total
		if got < prev {
			t.Fatalf("加消息后压力变小：%d → %d", prev, got)
		}
		prev = got
	}
}

// 该算的必须算进去：tool_calls 参数、工具 schema、图片。
func TestPressureCountsToolArgsSchemaAndImages(t *testing.T) {
	a, c := testAgent(t, 0, 100000)
	specs := []map[string]any{{"type": "function", "function": map[string]any{
		"name": "bash", "description": strings.Repeat("描述", 200),
	}}}

	base := a.pressureOfConv(c, "", specs)
	if base.Tools == 0 {
		t.Fatal("工具 schema 必须计入")
	}

	// tool_calls 参数：中文参数按 rune 算，不该被字节口径放大
	c.Messages = append(c.Messages, store.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
		Function: llm.FunctionCall{Name: "bash", Arguments: strings.Repeat("参", 200)},
	}}})
	withArgs := a.pressureOfConv(c, "", specs)
	if withArgs.Total <= base.Total {
		t.Fatal("tool_calls 参数必须计入")
	}
	want := costText(strings.Repeat("参", 200), a.ratioOf(c)) + costText("bash", a.ratioOf(c))
	if got := withArgs.Total - base.Total; got != want+msgOverheadTokens {
		t.Fatalf("参数计费应按 rune 折算：得到 %d，期望 %d（含消息开销）", got, want+msgOverheadTokens)
	}

	// 图片按张计固定档位，不按 base64 长度
	c.Messages = append(c.Messages, store.Message{Role: "user", Content: "看图", Images: []string{"data:image/png;base64,AAAA"}})
	withImg := a.pressureOfConv(c, "", specs)
	if got := withImg.Total - withArgs.Total; got != imageTokensPerImg+msgOverheadTokens+costText("看图", a.ratioOf(c)) {
		t.Fatalf("图片应按固定档位计：多出 %d", got)
	}
}

// 摘要覆盖过的部分不算压力——否则压过一次之后阈值永远成立。
func TestPressureSkipsSummarized(t *testing.T) {
	a, c := testAgent(t, 0, 100000)
	before := a.pressureOfConv(c, "", nil).Total
	c.SummaryUpto = c.Messages[3].Seq
	c.Summary = "旧摘要"
	after := a.pressureOfConv(c, "", nil).Total
	if after >= before {
		t.Fatalf("摘要覆盖后压力应下降：%d → %d", before, after)
	}
}

// 同一个 SummaryUpto、但摘要正文变了（合并/重写），surface 缓存必须重建，
// 否则会把旧摘要对应的视图继续复用。
func TestSurfaceCacheKeyedOnCheckpoint(t *testing.T) {
	a, c := testAgent(t, 0, 100000)
	surfaceMu.Lock()
	surfaceCacheMap = map[string]*surfaceCache{}
	surfaceMu.Unlock()

	a.buildSurface(c, nil, 2)
	c.Summary = "第一版摘要"
	a.buildSurface(c, nil, 2)
	first := surfaceCacheMap[c.ID]
	if first == nil {
		t.Fatal("缓存没建立")
	}
	c.Summary = "第二版摘要"
	a.buildSurface(c, nil, 2)
	second := surfaceCacheMap[c.ID]
	if second == first {
		t.Fatal("摘要变了却复用了同一个缓存条目")
	}
	if second.checkpoint != "第二版摘要" {
		t.Fatalf("缓存里的 checkpoint 不对：%q", second.checkpoint)
	}
}
