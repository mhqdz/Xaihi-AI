package tools

import (
	"testing"

	"xaihi/internal/config"
)

// 老 profile 里写着合并前的工具名时，合并后的工具仍要可用。
// 否则升级后模型会凭空失去一整类能力，而且没有任何报错。
func TestLegacyToolNameAlias(t *testing.T) {
	// 别名表本身（含插件类名字：测试环境没有插件清单，这里只查表）
	for legacy, want := range map[string]string{
		"hook_add": "hook", "kb_search": "kb", "web_get": "", "web_search": "web",
		"todo_done": "todo",
	} {
		got, ok := legacyToolName[legacy]
		if want == "" {
			if ok {
				t.Errorf("%s 不该在别名表里", legacy)
			}
			continue
		}
		if got != want {
			t.Errorf("%s 应映射到 %s，表里是 %q", legacy, want, got)
		}
	}

	// 内置工具走真实 ForProfile（每次取新 registry —— ForProfile 会就地删减传入的 map）
	for _, legacy := range []string{"hook_add", "todo_add", "hook_rm"} {
		p := config.Profile{Name: "t", Tools: []string{legacy}, Persistent: true}
		got := ForProfile(Registry(), p)
		if len(got) != 1 {
			t.Fatalf("%s 应该映射成一个工具，得到 %d 个", legacy, len(got))
		}
		for name := range got {
			if name != legacyToolName[legacy] {
				t.Errorf("%s 应映射到 %s，实际 %s", legacy, legacyToolName[legacy], name)
			}
		}
	}
}
