package tools

import (
	"xaihi/internal/config"
	"xaihi/internal/toolmeta"
)

// ForProfile 是运行时工具授权的唯一入口：发送请求与上下文估算必须共用。
// 空 Tools 表示不提供工具；人格、persistent、vision 约束在运行时再检查一次，
// 防止只改配置校验而遗漏 handoff、旧配置或直接构造 Profile 的路径。
func ForProfile(reg map[string]*Spec, p config.Profile) map[string]*Spec {
	if len(p.Tools) == 0 {
		return map[string]*Spec{}
	}
	selected := make(map[string]bool, len(p.Tools))
	for _, name := range p.Tools {
		selected[name] = true
		// 兼容旧配置：2026-12-09 把几个域的工具合并成了单个 action 型工具。
		// 老 profile 里写着旧名字时，只要勾了其中任意一个就放行合并后的那个。
		if merged, ok := legacyToolName[name]; ok {
			selected[merged] = true
		}
	}
	var persona config.PersonaProfile
	var personaErr error
	personaReady := false
	for name, spec := range reg {
		if !selected[name] {
			delete(reg, name)
			continue
		}
		group := spec.Category
		if group == "" {
			group = toolmeta.Category(name)
		}
		if toolmeta.NeedsPersistent(group) && !p.Persistent {
			delete(reg, name)
			continue
		}
		if toolmeta.NeedsVision(group) && !hasInput(p.Input, "image") {
			delete(reg, name)
			continue
		}
		if toolmeta.NeedsPersona(group) {
			if p.Persona == "" {
				delete(reg, name)
				continue
			}
			if !personaReady {
				persona, personaErr = config.ResolvePersonaProfile(p.Persona, p.Persistent)
				personaReady = true
			}
			if personaErr != nil {
				delete(reg, name)
				continue
			}
			switch toolmeta.Capability(name) {
			case toolmeta.CapabilityMemory:
				if !persona.Memory {
					delete(reg, name)
				}
			case toolmeta.CapabilityWiki:
				if !persona.Wiki {
					delete(reg, name)
				}
			}
		}
	}
	return reg
}

func hasInput(input []string, want string) bool {
	for _, x := range input {
		if x == want {
			return true
		}
	}
	return false
}

// legacyToolName：旧工具名 → 合并后的名字。
// 只用于读老 profile，别在新代码里加条目（合并时顺手加一行即可）。
var legacyToolName = map[string]string{
	"hook_add": "hook", "hook_list": "hook", "hook_rm": "hook",
	"kb_search": "kb", "kb_get": "kb",
	"web_search": "web", "web_fetch": "web",
	"todo_add": "todo", "todo_list": "todo", "todo_done": "todo",
}
