package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 重名要报错，而不是静默覆盖；改自己则允许。
func TestSavePluginDuplicate(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XAIHI_DATA_DIR", dir)

	base := PluginDraft{Name: "dup", Command: []string{"bash", "-c", "echo 1"}, TimeoutMs: 5000}
	if err := SavePlugin(base); err != nil {
		t.Fatalf("第一次保存应该成功: %v", err)
	}
	// 新建撞名（OriginalName 为空）→ 报错
	if err := SavePlugin(base); err == nil || !strings.Contains(err.Error(), "同名") {
		t.Fatalf("撞名应该报错，得到 %v", err)
	}
	// 改自己（OriginalName == name）→ 允许
	again := base
	again.OriginalName = "dup"
	again.Description = "改过"
	if err := SavePlugin(again); err != nil {
		t.Fatalf("改自己应该允许: %v", err)
	}
	// 改名撞到已存在的另一个插件 → 报错
	b := PluginDraft{Name: "other", Command: []string{"bash", "-c", "echo 2"}, TimeoutMs: 5000}
	if err := SavePlugin(b); err != nil {
		t.Fatal(err)
	}
	rename := b
	rename.OriginalName = "other"
	rename.Name = "dup"
	if err := SavePlugin(rename); err == nil {
		t.Fatal("改名撞到已存在的插件应该报错")
	}
	if _, err := os.Stat(filepath.Join(dir, "tools.d", "other.json")); err != nil {
		t.Errorf("失败的那次不该把原文件弄丢: %v", err)
	}
}

// 改名用的 OriginalName 会被拼成路径并 os.Remove：越界值必须直接拒绝，
// 而且不能碰 tools.d 外面的任何文件。
func TestSavePluginRejectsUnsafeOriginalName(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XAIHI_DATA_DIR", dir)

	// tools.d 的同级文件（就是 "../profiles" 想删的那个）
	outside := filepath.Join(dir, "profiles.json")
	if err := os.WriteFile(outside, []byte(`{"keep":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	bad := []string{"../profiles", "a/b", "..", "./x", "a b", "AB", "x.json"}
	for _, orig := range bad {
		d := PluginDraft{Name: "safe", OriginalName: orig, Command: []string{"bash", "-c", "echo 1"}}
		if err := SavePlugin(d); err == nil {
			t.Fatalf("OriginalName=%q 应该被拒绝", orig)
		}
		if _, err := os.Stat(outside); err != nil {
			t.Fatalf("OriginalName=%q 动了插件目录外的文件: %v", orig, err)
		}
	}
	// 空串 = 不涉及改名，应该照常新建
	if err := SavePlugin(PluginDraft{Name: "plain", Command: []string{"bash", "-c", "echo 1"}}); err != nil {
		t.Fatalf("空 OriginalName 应该允许新建: %v", err)
	}
	// 合法的旧名：改名后旧文件消失、新文件存在
	if err := SavePlugin(PluginDraft{Name: "old_name", Command: []string{"bash", "-c", "echo 2"}}); err != nil {
		t.Fatal(err)
	}
	if err := SavePlugin(PluginDraft{Name: "new_name", OriginalName: "old_name", Command: []string{"bash", "-c", "echo 2"}}); err != nil {
		t.Fatalf("合法改名应该成功: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tools.d", "old_name.json")); !os.IsNotExist(err) {
		t.Fatalf("改名后旧文件应已删除: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tools.d", "new_name.json")); err != nil {
		t.Fatalf("改名后新文件应存在: %v", err)
	}
}
