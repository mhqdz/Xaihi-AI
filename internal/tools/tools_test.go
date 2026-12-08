package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xaihi/internal/config"
	"xaihi/internal/hook"
	"xaihi/internal/llm"
	"xaihi/internal/memory"
	"xaihi/internal/store"
	"xaihi/internal/todo"
	"xaihi/internal/wiki"
)

func TestBashOK(t *testing.T) {
	spec := Registry()["bash"]
	out, err := spec.Run(context.Background(), map[string]any{"command": "echo hello; exit 3"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := out.(string)
	if !strings.Contains(s, "[exit 3]") || !strings.Contains(s, "hello") {
		t.Fatalf("输出不对: %q", s)
	}
}

func TestBashTimeoutKillsGroup(t *testing.T) {
	spec := Registry()["bash"]
	out, err := spec.Run(context.Background(), map[string]any{"command": "sleep 30; echo never", "timeout": float64(5)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := out.(string)
	if !strings.Contains(s, "[timeout]") {
		t.Fatalf("应超时: %q", s)
	}
	if strings.Contains(s, "never") {
		t.Fatalf("超时后不应有输出: %q", s)
	}
}

func conv() *Env {
	msgs := []store.Message{
		{Seq: 1, Role: "user", Content: "生成一个鹈鹕骑自行车的 SVG"},
		{Seq: 2, Role: "assistant", Content: "```svg\n<svg>pelican</svg>\n```"},
		{Seq: 3, Role: "user", Content: "再画一只猫"},
		{Seq: 4, Role: "tool", Content: strings.Repeat("x", 5000)},
	}
	return &Env{Messages: msgs}
}

func TestRecallKeyword(t *testing.T) {
	spec := Registry()["recall"]
	out, err := spec.Run(context.Background(), map[string]any{"query": "鹈鹕 pelican"}, conv())
	if err != nil {
		t.Fatal(err)
	}
	s := out.(string)
	if !strings.Contains(s, "#1") || !strings.Contains(s, "鹈鹕") {
		t.Fatalf("关键词未命中: %q", s)
	}
}

func TestRecallRegex(t *testing.T) {
	spec := Registry()["recall"]
	out, _ := spec.Run(context.Background(), map[string]any{"query": "(鹈鹕|pelican).*SVG", "re": true}, conv())
	s := out.(string)
	if !strings.Contains(s, "#1") {
		t.Fatalf("正则未命中: %q", s)
	}
	if !strings.Contains(s, "#3") {
		// 第 3 条是"再画一只猫"，不该命中
	} else {
		t.Fatalf("正则误命中: %q", s)
	}
}

func TestRecallBadRegex(t *testing.T) {
	spec := Registry()["recall"]
	out, _ := spec.Run(context.Background(), map[string]any{"query": "(未闭合", "re": true}, conv())
	if !strings.Contains(out.(string), "正则编译失败") {
		t.Fatalf("应报正则错误: %q", out)
	}
}

func TestRecallAround(t *testing.T) {
	spec := Registry()["recall"]
	out, _ := spec.Run(context.Background(), map[string]any{"around": float64(2)}, conv())
	s := out.(string)
	if !strings.Contains(s, "#1") || !strings.Contains(s, "#3") {
		t.Fatalf("around 2 应包含 #1..#3: %q", s)
	}
	if !strings.Contains(s, "#4") {
		t.Fatalf("around 2（±2）应含 #4: %q", s)
	}
}

func TestRecallNoEnv(t *testing.T) {
	spec := Registry()["recall"]
	out, _ := spec.Run(context.Background(), map[string]any{"query": "x"}, nil)
	if !strings.Contains(out.(string), "没有会话上下文") {
		t.Fatalf("无上下文应明确报错: %q", out)
	}
}

func TestRecallMiss(t *testing.T) {
	spec := Registry()["recall"]
	out, _ := spec.Run(context.Background(), map[string]any{"query": "绝不存在的词"}, conv())
	if !strings.Contains(out.(string), "没有命中") {
		t.Fatalf("未命中应明确提示: %q", out)
	}
}

func memoryToolEnv(root string) *Env {
	return &Env{
		Memory: memory.New(root),
		ConvID: 42,
		Messages: []store.Message{
			{Seq: 6, Role: "user", Content: "请记住这个约定"},
			{Seq: 7, Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "call-memory-1"}}},
		},
	}
}

func TestMemoryToolsEvidenceListAndSupersede(t *testing.T) {
	root := t.TempDir()
	env := memoryToolEnv(root)
	out, err := runMemorySave(context.Background(), map[string]any{
		"body": "回答前先核对证据", "kind": "约定", "basis": memory.BasisExplicit,
	}, env)
	if err != nil || !strings.Contains(out.(string), "conv:42#7") {
		t.Fatalf("memory_save 应自动记录精确来源：%v, %v", out, err)
	}
	all, err := env.Memory.List()
	if err != nil || len(all) != 1 {
		t.Fatalf("保存后 List = %+v, %v", all, err)
	}
	old := all[0]
	if old.Field(memory.FSource) != "conv:42#7" || old.Field(memory.FBasis) != memory.BasisExplicit {
		t.Errorf("证据元数据不对：%+v", old.Fields)
	}
	listed, _ := runMemoryList(context.Background(), nil, env)
	for _, want := range []string{old.Name, old.Revision, "basis=explicit", "source: conv:42#7"} {
		if !strings.Contains(listed.(string), want) {
			t.Errorf("memory_list 缺少 %q：%s", want, listed)
		}
	}

	out, err = runMemorySupersede(context.Background(), map[string]any{
		"name": old.Name, "revision": old.Revision, "body": "回答前先核对原始转录", "basis": memory.BasisVerified,
	}, env)
	if err != nil || !strings.Contains(out.(string), "已用") {
		t.Fatalf("memory_supersede = %v, %v", out, err)
	}
	active, _ := env.Memory.List()
	if len(active) != 1 || active[0].Name == old.Name || active[0].Body != "回答前先核对原始转录" {
		t.Errorf("替换后 active 不对：%+v", active)
	}
	if active[0].Field(memory.FSupersedes) != old.Name || active[0].Field(memory.FSource) != "conv:42#7" {
		t.Errorf("替换链或新来源不对：%+v", active[0].Fields)
	}
	oldRaw, err := os.ReadFile(filepath.Join(root, "global", old.Name+".md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"status: superseded", "superseded_by: " + active[0].Name, "回答前先核对证据"} {
		if !strings.Contains(string(oldRaw), want) {
			t.Errorf("旧文件缺少 %q：\n%s", want, oldRaw)
		}
	}

	stale, _ := runMemorySupersede(context.Background(), map[string]any{
		"name": old.Name, "revision": old.Revision, "body": "过期写入",
	}, env)
	if !strings.Contains(stale.(string), "版本冲突") {
		t.Errorf("旧 revision 不该再次替换成功：%v", stale)
	}
}

func TestMemorySaveDefaultsToInferredAndRejectsBadBasis(t *testing.T) {
	env := memoryToolEnv(t.TempDir())
	if out, _ := runMemorySave(context.Background(), map[string]any{"body": "模型推测"}, env); !strings.Contains(out.(string), "basis=inferred") {
		t.Errorf("默认依据应为 inferred：%v", out)
	}
	if out, _ := runMemorySave(context.Background(), map[string]any{"body": "坏依据", "basis": "certain"}, env); !strings.Contains(out.(string), "未知 basis") {
		t.Errorf("非法 basis 应该被拒：%v", out)
	}
	all, _ := env.Memory.List()
	if len(all) != 1 || all[0].Field(memory.FBasis) != memory.BasisInferred {
		t.Errorf("非法写入不该落盘：%+v", all)
	}
}

func TestWikiToolsEndToEnd(t *testing.T) {
	env := &Env{Wiki: wiki.New(t.TempDir())}
	out, err := runWikiWrite(context.Background(), map[string]any{
		"name": "index", "body": "工作索引", "kb_links": "0100,0004",
	}, env)
	if err != nil || !strings.Contains(out.(string), "已保存") {
		t.Fatalf("wiki_write = %v, %v", out, err)
	}
	created, _ := env.Wiki.Read("index")
	listed, _ := runWikiList(context.Background(), nil, env)
	if !strings.Contains(listed.(string), "kb=0004,0100") || !strings.Contains(listed.(string), created.Revision) {
		t.Errorf("wiki_list 缺少链接或 revision：%v", listed)
	}
	searched, _ := runWikiSearch(context.Background(), map[string]any{"query": "0004"}, env)
	if !strings.Contains(searched.(string), "工作索引") {
		t.Errorf("wiki_search 没命中：%v", searched)
	}
	read, _ := runWikiRead(context.Background(), map[string]any{"name": "index"}, env)
	if !strings.Contains(read.(string), "工作索引") {
		t.Errorf("wiki_read = %v", read)
	}
	bad, _ := runWikiWrite(context.Background(), map[string]any{"name": "index", "body": "覆盖"}, env)
	if !strings.Contains(bad.(string), "必须携带 revision") {
		t.Errorf("无 revision 更新应该被拒：%v", bad)
	}
	updated, _ := runWikiWrite(context.Background(), map[string]any{
		"name": "index", "body": "新索引", "revision": created.Revision,
	}, env)
	if !strings.Contains(updated.(string), "已保存") {
		t.Errorf("正常更新失败：%v", updated)
	}
	current, _ := env.Wiki.Read("index")
	deleted, _ := runWikiDelete(context.Background(), map[string]any{"name": "index", "revision": current.Revision}, env)
	if !strings.Contains(deleted.(string), "未改动") {
		t.Errorf("wiki_delete = %v", deleted)
	}
	if out, _ := runWikiList(context.Background(), nil, &Env{}); !strings.Contains(out.(string), "不可用") {
		t.Errorf("未启用人格 wiki 时应明确不可用：%v", out)
	}
}

// 钩子工具：一个 hook 工具 + action 分发；真的入库、绑当前会话、能 list 读回、能删
// （2026-12 起定义不再落散文件 —— 文件通道被手写绕过出过事故；
//
//	2026-12-09 起三个工具合并成 hook，参数收窄到 name/prompt/uses/ttl_h）
func TestHookTools(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XAIHI_DATA_DIR", dir)
	env := &Env{ConvID: 77}

	out, err := runHook(context.Background(), map[string]any{
		"action": "add", "name": "steam-guard",
		"prompt": "盯着 steam，玩超过 90 分钟提醒我", "uses": 5.0,
	}, env)
	if err != nil {
		t.Fatalf("hook add: %v", err)
	}
	ret, _ := out.(string)
	if !strings.Contains(ret, "steam-guard") || !strings.Contains(ret, "#77") {
		t.Fatalf("返回不对: %v", out)
	}
	// 返回文本必须带链式模板 —— 钩子不会自己响，得教它怎么接
	if !strings.Contains(ret, "xaihi trigger") || !strings.Contains(ret, "systemd-run") {
		t.Fatalf("返回缺链式模板: %v", out)
	}

	m, err := hook.Open(config.DataPath("xaihi.db"), config.DataPath("hooks"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defs := m.List()
	if len(defs) != 1 || defs[0].ConvID != 77 || defs[0].MaxUses != 5 {
		t.Fatalf("入库不对: %+v", defs)
	}
	// 确认不在文件里了（文件通道关闭）
	if _, err := os.Stat(filepath.Join(dir, "hooks", "steam-guard.json")); !os.IsNotExist(err) {
		t.Fatal("钩子不应该再落散文件")
	}

	out, _ = runHook(context.Background(), map[string]any{"action": "list"}, env)
	if !strings.Contains(out.(string), "steam-guard") || !strings.Contains(out.(string), "#77") {
		t.Fatalf("list 不对: %v", out)
	}
	if out, _ := runHook(context.Background(), map[string]any{"action": "rm", "name": "steam-guard"}, env); !strings.Contains(out.(string), "已删除") {
		t.Fatalf("rm 不对: %v", out)
	}
	if defs := m.List(); len(defs) != 0 {
		t.Fatalf("删完还有: %+v", defs)
	}

	// 非法名字要被拒（路径穿越）
	if out, _ := runHook(context.Background(), map[string]any{"action": "add", "name": "../x", "prompt": "p"}, env); !strings.Contains(out.(string), "✗") {
		t.Fatalf("非法名字应该被拒: %v", out)
	}
	// 没有会话上下文 → 拒绝（注册入口只有这一个）
	if out, _ := runHook(context.Background(), map[string]any{"action": "add", "name": "x", "prompt": "p"}, &Env{}); !strings.Contains(out.(string), "没有会话 id") {
		t.Fatalf("无会话应被拒: %v", out)
	}
	// 未知 action
	if out, _ := runHook(context.Background(), map[string]any{"action": "nope"}, env); !strings.Contains(out.(string), "add / list / rm") {
		t.Fatalf("未知 action 应报错: %v", out)
	}
}

// 待办工具：一个 todo 工具 + action 分发（2026-12-09 从三条合并）
func TestTodoTools(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XAIHI_DATA_DIR", dir)
	env := &Env{ConvID: 9}

	out, err := runTodo(context.Background(), map[string]any{
		"action": "add", "what": "交周报", "at": "2026-11-11 09:00",
	}, env)
	if err != nil || !strings.Contains(out.(string), "已记下待办") {
		t.Fatalf("todo add = %v, %v", out, err)
	}
	list, _ := runTodo(context.Background(), map[string]any{"action": "list"}, env)
	if !strings.Contains(list.(string), "交周报") || !strings.Contains(list.(string), "11-11 09:00") {
		t.Fatalf("todo list = %v", list)
	}
	items, _ := todo.Open(config.DataPath("todos.json")).List()
	if len(items) != 1 || items[0].ConvID != 9 {
		t.Fatalf("落盘不对: %+v", items)
	}
	done, _ := runTodo(context.Background(), map[string]any{"action": "done", "id": items[0].ID}, env)
	if !strings.Contains(done.(string), "已标记完成") {
		t.Fatalf("todo done = %v", done)
	}
	if pend, _ := todo.Open(config.DataPath("todos.json")).Pending(0); len(pend) != 0 {
		t.Errorf("完成之后不该还在 pending: %+v", pend)
	}
	// 空内容
	if out, _ := runTodo(context.Background(), map[string]any{"action": "add", "what": " "}, env); !strings.Contains(out.(string), "✗") {
		t.Errorf("空内容应该被拒: %v", out)
	}
	// 时间看不懂
	if out, _ := runTodo(context.Background(), map[string]any{"action": "add", "what": "x", "at": "明天"}, env); !strings.Contains(out.(string), "✗") {
		t.Errorf("非法时间应该被拒: %v", out)
	}
	// done 缺 id
	if out, _ := runTodo(context.Background(), map[string]any{"action": "done"}, env); !strings.Contains(out.(string), "需要 id") {
		t.Errorf("done 缺 id 应报错: %v", out)
	}
	// 未知 action
	if out, _ := runTodo(context.Background(), map[string]any{"action": "nope"}, env); !strings.Contains(out.(string), "add / list / done") {
		t.Errorf("未知 action 应报错: %v", out)
	}
}
