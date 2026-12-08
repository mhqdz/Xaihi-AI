package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadSystemPromptGeneratesRuntimeCopy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XAIHI_DATA_DIR", dir)

	got := LoadSystemPrompt()
	if strings.TrimSpace(got) == "" {
		t.Fatal("缺失运行时文件时应该返回内置默认提示")
	}
	path := filepath.Join(dir, "system-prompt.md")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("应该自动生成运行时副本：%v", err)
	}
	if strings.TrimSpace(string(b)) != strings.TrimSpace(got) {
		t.Fatal("运行时副本和内置默认提示不一致")
	}
}

func TestLoadSystemPromptKeepsExplicitEmptyFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XAIHI_DATA_DIR", dir)
	path := filepath.Join(dir, "system-prompt.md")
	if err := os.WriteFile(path, []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := LoadSystemPrompt(); got != "" {
		t.Fatalf("空文件应该表示关闭全局提示，得到 %q", got)
	}
}
