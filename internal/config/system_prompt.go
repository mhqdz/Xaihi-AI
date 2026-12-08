package config

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"

	"xaihi/internal/logx"
)

//go:embed default-system-prompt.md
var embeddedSystemPrompt string

// SystemPromptPath 是运行时可编辑的全局 system prompt 文件。
// 不放进 profiles.json：它是所有 profile 共用的稳定前缀。
func SystemPromptPath() string { return DataPath("system-prompt.md") }

// DefaultSystemPrompt 返回编译进二进制的初始版本。
func DefaultSystemPrompt() string { return strings.TrimSpace(embeddedSystemPrompt) }

// LoadSystemPrompt 读运行时副本；首次初始化时自动从内置模板生成副本。
// 这样用户不需要手动复制文件，之后又可以直接编辑 ~/.data/xaihi/system-prompt.md。
func LoadSystemPrompt() string {
	path := SystemPromptPath()
	if b, err := os.ReadFile(path); err == nil {
		// 空文件是用户明确关闭全局提示，不再偷偷恢复默认值。
		return strings.TrimSpace(string(b))
	} else if !os.IsNotExist(err) {
		logx.Warn("读取全局 system prompt 失败：%v；使用内置默认", err)
	}

	text := DefaultSystemPrompt()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		logx.Warn("创建全局 system prompt 目录失败：%v", err)
		return text
	}
	if err := WriteFileAtomic(path, []byte(text+"\n"), 0o644); err != nil {
		logx.Warn("生成全局 system prompt 副本失败：%v", err)
	} else {
		logx.Info("已从内置模板生成全局 system prompt：%s", path)
	}
	return text
}

// SaveSystemPrompt 保存全局 system prompt。写空文件表示明确关闭全局提示；
// 下次启动仍会读取这个空文件，不会自动重新生成默认值。
func SaveSystemPrompt(text string) error {
	return WriteFileAtomic(SystemPromptPath(), []byte(strings.TrimSpace(text)+"\n"), 0o644)
}
