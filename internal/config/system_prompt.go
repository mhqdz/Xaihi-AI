package config

import (
	_ "embed"
	"os"
	"strings"
)

//go:embed default-system-prompt.md
var embeddedSystemPrompt string

// SystemPromptPath 是运行时可编辑的全局 system prompt 文件。
// 不放进 profiles.json：它是所有 profile 共用的稳定前缀。
func SystemPromptPath() string { return DataPath("system-prompt.md") }

// DefaultSystemPrompt 返回编译进二进制的初始版本。
func DefaultSystemPrompt() string { return strings.TrimSpace(embeddedSystemPrompt) }

// LoadSystemPrompt 优先读用户自己的运行时副本；不存在时用内置默认。
func LoadSystemPrompt() string {
	if b, err := os.ReadFile(SystemPromptPath()); err == nil && strings.TrimSpace(string(b)) != "" {
		return strings.TrimSpace(string(b))
	}
	return DefaultSystemPrompt()
}

// SaveSystemPrompt 保存全局 system prompt。空内容表示禁用全局提示，
// 但不会删除用户文件，便于恢复；下次写入仍可覆盖。
func SaveSystemPrompt(text string) error {
	return WriteFileAtomic(SystemPromptPath(), []byte(strings.TrimSpace(text)+"\n"), 0o644)
}
