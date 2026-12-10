package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"xaihi/internal/config"
	"xaihi/internal/store"
)

// failSummaryStore：让 SaveSummary 可控地失败，用来验证"先落库、再改内存"。
type failSummaryStore struct {
	store.Store
	fail bool
}

func (f *failSummaryStore) SaveSummary(id string, summary string, upto int, model string, at time.Time) error {
	if f.fail {
		return errors.New("磁盘写失败")
	}
	return f.Store.SaveSummary(id, summary, upto, model, at)
}

// 摘要检查点必须"提交成功后才生效"：
// 写库失败时内存里的 c 不能变，否则 liveMessages 会按一个库里并不存在的检查点隐藏历史，
// 本轮与下一轮看到的历史不一致（下一轮会突然多出几万 token）。
func TestSummarizeCommitBeforeApply(t *testing.T) {
	var summaryCalls, mainCalls int32
	up := fakeSummaryUpstream(t, &summaryCalls, &mainCalls)
	defer up.Close()

	st, err := store.NewSQLite(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fs := &failSummaryStore{Store: st, fail: true}
	prof := config.Profile{Name: "t", BaseURL: up.URL, Model: "m",
		MaxPromptTokens: 1000, CompactPct: 80, KeepMessages: 2, Tools: []string{"bash"}}
	a := New(config.Config{BaseURL: up.URL, Model: "m", KeepMessages: 2}, fs, prof)
	c := longConv(t, st) // 20 条，足够触发摘要

	surfaceMu.Lock()
	surfaceCacheMap = map[string]*surfaceCache{}
	surfaceMu.Unlock()

	if err := a.maybeSummarize(context.Background(), c, 2, "", nil); err == nil {
		t.Fatal("写库失败时应把错误交给调用方")
	}
	if c.SummaryUpto != 0 || c.Summary != "" {
		t.Fatalf("写库失败时内存不许改：summary=%q upto=%d", c.Summary, c.SummaryUpto)
	}

	// 恢复正常后重试必须能成功，并且内存与库一致
	fs.fail = false
	if err := a.maybeSummarize(context.Background(), c, 2, "", nil); err != nil {
		t.Fatalf("重试应成功：%v", err)
	}
	if c.Summary == "" || c.SummaryUpto == 0 {
		t.Fatal("成功后内存里应有检查点")
	}
	saved, err := st.Get(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Summary != c.Summary || saved.SummaryUpto != c.SummaryUpto {
		t.Fatalf("库与内存不一致：库(%q,%d) 内存(%q,%d)",
			saved.Summary, saved.SummaryUpto, c.Summary, c.SummaryUpto)
	}
}
