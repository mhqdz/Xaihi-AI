// Package config 只做一件事：决定"跟谁说话"。
package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"xaihi/internal/logx"
)

type Config struct {
	BaseURL      string `json:"base_url"` // 例如 http://127.0.0.1:18320/9/v1（走 path 路由）
	Model        string `json:"model"`
	APIKey       string `json:"api_key"`
	DataDir      string `json:"data_dir"` // JSON 存储目录（P0 先不用 sqlite）
	WebDir       string `json:"web_dir"`  // 前端构建产物目录
	System       string `json:"system"`   // 系统提示（空 = 不加）
	KeepMessages int    `json:"keep_messages"`
}

func Default() Config {
	home, _ := os.UserHomeDir()
	return Config{
		// 基址与模型留空：严格依赖配置（profiles.json / endpoints.json）。
		// 之前这里有 Qwen3.5-9B-int4-ov 之类的默认值，早就和现实脱节，
		// 而且会让人以为"没配置也能跑"。
		BaseURL:      "",
		Model:        "",
		APIKey:       "",
		DataDir:      filepath.Join(home, ".data/xaihi"),
		WebDir:       "web/dist",
		System:       "", // 系统提示只在 profiles.json 里维护（见 docs/DESIGN.md）
		KeepMessages: 16,
	}
}

func path() string {
	if v := os.Getenv("XAIHI_CONFIG"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config/xaihi/config.json")
}

// Load 读配置；文件不存在就返回默认值（不创建文件，避免无意义副作用）。
// DataDir：所有本地数据的根目录。默认 ~/.data/xaihi，XAIHI_DATA_DIR 可覆盖。
//
// 以前只有数据库跟 XAIHI_DATA_DIR 走，profiles.json / settings.json / wake.token /
// shots / tools.d / tasks.d 全都硬编码在 ~/.data/xaihi 下 —— 于是「设了 DATA_DIR 的
// 实例」其实只隔离了一半：库是新的，配置和插件还是的原来那份。
func DataDir() string {
	if v := os.Getenv("XAIHI_DATA_DIR"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".data", "xaihi")
}

// DataPath：拼在 DataDir 下的路径，elem 是若干段。
func DataPath(elem ...string) string {
	return filepath.Join(append([]string{DataDir()}, elem...)...)
}

func Load() Config {
	c := Default()
	if b, err := os.ReadFile(path()); err == nil {
		// 配置文件坏了不能静默退回默认值：那样用户会以为"设置丢了"
		logx.Check("解析 config.json（已用默认值）", json.Unmarshal(b, &c))
	}
	if v := os.Getenv("XAIHI_BASE_URL"); v != "" {
		c.BaseURL = v
	}
	if v := os.Getenv("XAIHI_MODEL"); v != "" {
		c.Model = v
	}
	if v := os.Getenv("XAIHI_DATA_DIR"); v != "" {
		c.DataDir = v
	}
	if v := os.Getenv("XAIHI_MAX_PROMPT_CHARS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
		}
	}
	if v := os.Getenv("XAIHI_WEB_DIR"); v != "" {
		c.WebDir = v
	}
	// 全局 system prompt 独立于 profile：所有 profile 共用，运行时文件优先，
	// 没有用户副本时使用编译进二进制的默认版本。
	c.System = LoadSystemPrompt()
	return c
}
