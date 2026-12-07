package agent

import (
	"strings"
	"testing"

	"xaihi/internal/config"
	"xaihi/internal/llm"
	"xaihi/internal/store"
)

func clearSurfaceCache() {
	surfaceMu.Lock()
	surfaceCacheMap = map[string]*surfaceCache{}
	surfaceMu.Unlock()
}

func totalImages(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		n += countImages(m.Content)
	}
	return n
}

func imageURLs(msgs []llm.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		parts, ok := m.Content.([]map[string]any)
		if !ok {
			continue
		}
		for _, p := range parts {
			if iu, ok := p["image_url"].(map[string]string); ok {
				b.WriteString(iu["url"])
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}

func isCompactNoteMsg(m llm.Message) bool {
	s, ok := m.Content.(string)
	return ok && strings.HasPrefix(s, "（上下文压缩：")
}

// F-8-1：连续两张图时，surface 里只保留最后一张（缓存里的旧图也要被剥掉）。
func TestSurfaceKeepsOnlyLastImage(t *testing.T) {
	st, err := store.NewSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	prof := config.Profile{Name: "p", Model: "m", MaxPromptTokens: 100000, KeepMessages: 2}
	a := New(config.Config{Model: "m", KeepMessages: 2}, st, prof)

	c := &store.Conversation{Title: "图"}
	c.Messages = append(c.Messages,
		store.Message{Role: "user", Content: "第一张", Images: []string{"data:image/png;base64,AAA"}},
		store.Message{Role: "assistant", Content: "看到了"},
	)
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	clearSurfaceCache()
	if s, _ := a.buildSurface(c, nil, 2); totalImages(s) != 1 {
		t.Fatalf("第一张图应该保留: %d", totalImages(s))
	}

	// 追加第二张图：整份 surface 只留最后一张，旧图不能再留在缓存里
	c.Messages = append(c.Messages, store.Message{Role: "user", Content: "第二张", Images: []string{"data:image/png;base64,BBB"}})
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	s, _ := a.buildSurface(c, nil, 2)
	if n := totalImages(s); n != 1 {
		t.Fatalf("连续带图时只该保留一张，实际 %d 张", n)
	}
	urls := imageURLs(s)
	if !strings.Contains(urls, "BBB") || strings.Contains(urls, "AAA") {
		t.Fatalf("保留的应该是最后一张图，实际:\n%s", urls)
	}
}

// F-8-2：压缩过一次后回到预算内，压缩说明不能被丢掉。
func TestCompactNoteSurvivesUnderBudget(t *testing.T) {
	st, err := store.NewSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// budget = MaxPromptTokens*4*80% ≈ 2998
	prof := config.Profile{Name: "p", Model: "m", MaxPromptTokens: 937, CompactPct: 80, KeepMessages: 2}
	a := New(config.Config{Model: "m", KeepMessages: 2}, st, prof)

	c := &store.Conversation{Title: "长"}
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
	clearSurfaceCache()
	s1, compacted := a.buildSurface(c, nil, 2)
	if !compacted || len(s1) == 0 || !isCompactNoteMsg(s1[0]) {
		t.Fatalf("第一次应该压缩并带说明，compacted=%v len=%d", compacted, len(s1))
	}

	// 只追加一点点：prev 已压到预算内，本轮不该再压缩，说明必须还在
	c.Messages = append(c.Messages, store.Message{Role: "user", Content: "继续"})
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}
	s2, compacted2 := a.buildSurface(c, nil, 2)
	if compacted2 {
		t.Fatal("回到预算内不该再压缩")
	}
	if len(s2) == 0 || !isCompactNoteMsg(s2[0]) {
		t.Fatal("压缩说明丢了：模型会看到内容凭空少了一截，却没有 recall 指引")
	}
}

// F-8-3：同一会话换 profile（reasoning 字段不同）时缓存必须失效。
func TestSurfaceCacheInvalidatesOnProfile(t *testing.T) {
	st, err := store.NewSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := &store.Conversation{Title: "x"}
	c.Messages = append(c.Messages,
		store.Message{Role: "user", Content: "hi"},
		store.Message{Role: "assistant", Content: "yo", Reasoning: "想一想"},
	)
	if err := st.Save(c); err != nil {
		t.Fatal(err)
	}

	p1 := config.Profile{Name: "p1", Model: "m", MaxPromptTokens: 100000, KeepMessages: 2}
	p2 := p1
	p2.Name = "p2"
	a1 := New(config.Config{Model: "m", KeepMessages: 2}, st, p1)
	a2 := New(config.Config{Model: "m", KeepMessages: 2}, st, p2)
	a1.llm.LearnReasoningField("reasoning_content")
	a2.llm.LearnReasoningField("reasoning")

	clearSurfaceCache()
	s1, _ := a1.buildSurface(c, nil, 2)
	if !hasReasoningField(s1, "reasoning_content") {
		t.Fatal("p1 应该回传 reasoning_content")
	}
	s2, _ := a2.buildSurface(c, nil, 2)
	if hasReasoningField(s2, "reasoning_content") {
		t.Fatal("换 profile 后还在用旧 reasoning 字段（缓存没失效）")
	}
	if !hasReasoningField(s2, "reasoning") {
		t.Fatal("p2 应该回传 reasoning 字段")
	}
}

func hasReasoningField(msgs []llm.Message, field string) bool {
	for _, m := range msgs {
		if field == "reasoning_content" && m.ReasoningContent != "" {
			return true
		}
		if field == "reasoning" && m.Reasoning != "" {
			return true
		}
	}
	return false
}
