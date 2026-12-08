package web

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xaihi/internal/agent"
	"xaihi/internal/config"
)

// agentEntry：缓存的 Agent + 它对应的 profile 指纹。
//
// 指纹的作用：改完设置（换模型、改工具清单、改思考强度、改人格、改接口）
// 不用重启，下一次请求发现指纹变了就重建 —— 否则缓存会一直用旧配置。
type agentEntry struct {
	fingerprint string
	ag          *agent.Agent
}

// agentFor：按 profile 取 Agent，进程内缓存。
//
// Agent 现在只装"配置 + 依赖"，不可变，所以同一个实例可以被多个会话
// 并发使用。以前是每次请求 agent.New（会重复读人格、重复跑记忆迁移检查），
// 而没带 profile 的请求又去改共享实例的字段 —— 两种语义混在一起。
//
// 注意：profile.AutoCaps 只在这里（构造时）探测一次上游能力；之后上游改了
// 窗口/输出上限，要等指纹变化或重启才会重新探测。
func (s *Server) agentFor(prof config.Profile) *agent.Agent {
	s.agMu.Lock()
	cfg := s.cfg
	fp := profileFingerprint(cfg, prof)
	if e, ok := s.agents[prof.Name]; ok && e.fingerprint == fp {
		s.agMu.Unlock()
		return e.ag
	}
	s.agMu.Unlock()

	ag := agent.New(cfg, s.st, prof)

	s.agMu.Lock()
	if s.agents == nil {
		s.agents = map[string]agentEntry{}
	}
	s.agents[prof.Name] = agentEntry{fingerprint: fp, ag: ag}
	s.agMu.Unlock()
	return ag
}

// profileFingerprint：决定"这个 profile 对应的 Agent 还能不能复用"。
//
// 以前只有 json.Marshal(profile)：人格正文、接口地址/密钥（endpoints.json
// 或服务环境变量）、人格能力文件改了都不会失效 —— 改完设置必须重启才生效。
func profileFingerprint(cfg config.Config, p config.Profile) string {
	var b strings.Builder
	if j, err := json.Marshal(p); err == nil {
		b.Write(j)
	} else {
		b.WriteString(p.Name) // 极端情况：退化成只按名字缓存
	}
	// 实际请求用的地址/密钥。profile 引用 endpoints.json 时，改接口不会改 profile JSON。
	r := p.Resolve()
	base, key := r.BaseURL, r.APIKey
	if base == "" {
		base = cfg.BaseURL
	}
	if key == "" {
		key = cfg.APIKey
	}
	fmt.Fprintf(&b, "\x00base=%s\x00key=%s\x00model=%s\x00keep=%d\x00data=%s\x00system=%s",
		base, keyPrefix(key), cfg.Model, cfg.KeepMessages, cfg.DataDir, fileHashText(cfg.System))
	// 人格正文（会拼进系统提示）与人格能力文件（决定 memory/wiki 是否启用）
	if p.Persona != "" {
		fmt.Fprintf(&b, "\x00persona=%s\x00caps=%s",
			fileHash(filepath.Join(config.PersonasDir(), p.Persona+".md")),
			fileHash(config.PersonaProfilePath(p.Persona)))
	}
	return b.String()
}

// keyPrefix：指纹里只放密钥前 8 位，够区分"换没换"，又不至于把整串写进内存快照/日志
func keyPrefix(k string) string {
	if len(k) > 8 {
		return k[:8]
	}
	return k
}

// fileHash：文件内容哈希（不存在返回 "-"）。用内容而不是 mtime：
// 同一秒内改两次 mtime 可能不变，而人格改动必须立刻生效。
func fileHash(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "-"
	}
	sum := sha256.Sum256(b)
	return fmt.Sprintf("%x", sum[:8])
}

func fileHashText(text string) string {
	sum := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x", sum[:8])
}
