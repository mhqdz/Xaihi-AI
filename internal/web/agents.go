package web

import (
	"encoding/json"

	"xaihi/internal/agent"
	"xaihi/internal/config"
)

// agentEntry：缓存的 Agent + 它对应的 profile 指纹。
//
// 指纹的作用：改完设置（换模型、改工具清单、改思考强度）不用重启，
// 下一次请求发现指纹变了就重建 —— 否则缓存会一直用旧配置。
type agentEntry struct {
	fingerprint string
	ag          *agent.Agent
}

// agentFor：按 profile 取 Agent，进程内缓存。
//
// Agent 现在只装"配置 + 依赖"，不可变，所以同一个实例可以被多个会话
// 并发使用。以前是每次请求 agent.New（会重复读人格、重复跑记忆迁移检查），
// 而没带 profile 的请求又去改共享实例的字段 —— 两种语义混在一起。
func (s *Server) agentFor(prof config.Profile) *agent.Agent {
	fp := profileFingerprint(prof)
	s.agMu.Lock()
	if e, ok := s.agents[prof.Name]; ok && e.fingerprint == fp {
		s.agMu.Unlock()
		return e.ag
	}
	s.agMu.Unlock()

	ag := agent.New(s.cfg, s.st, prof)

	s.agMu.Lock()
	if s.agents == nil {
		s.agents = map[string]agentEntry{}
	}
	s.agents[prof.Name] = agentEntry{fingerprint: fp, ag: ag}
	s.agMu.Unlock()
	return ag
}

// profileFingerprint：profile 的稳定指纹（字段顺序由 json 保证）
func profileFingerprint(p config.Profile) string {
	b, err := json.Marshal(p)
	if err != nil {
		return p.Name // 极端情况：退化成只按名字缓存
	}
	return string(b)
}
