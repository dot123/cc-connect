package core

import (
	"context"
	"log/slog"
	"path/filepath"
	"time"
)

// skillsForAgent takes a fresh catalog or directory snapshot. Registries are request-local:
// changing a work directory or rebinding a channel cannot leave stale skill
// contents in another channel's cache. No model session is started here.
func (e *Engine) skillsForAgent(agent Agent) *SkillRegistry {
	registry, err := e.loadSkillsForAgent(agent)
	if err != nil {
		slog.Warn("skill: load agent catalog", "agent", agent.Name(), "error", err)
		return NewSkillRegistry()
	}
	return registry
}

func (e *Engine) loadSkillsForAgent(agent Agent) (*SkillRegistry, error) {
	if provider, ok := agent.(SkillCatalogProvider); ok {
		ctx, cancel := context.WithTimeout(e.ctx, 10*time.Second)
		defer cancel()
		skills, err := provider.ListSkills(ctx)
		if err != nil {
			return nil, err
		}
		registry := NewSkillRegistry()
		registry.SetSkills(skills)
		return registry, nil
	}
	if sp, ok := agent.(SkillProvider); ok {
		registry := NewSkillRegistry()
		registry.SetDirs(sp.SkillDirs())
		// docker 隔离：bot 级插件技能根在启动期快照过一次，之后新建的插件
		// 目录不会进快照 —— 列举时实时刷新插件根（skills/ 已在
		// SkillDirs() 的会话级发现里，无重复）。
		if e.dockerRT != nil && e.dockerCfg.Name != "" {
			botConfig := filepath.Join(e.dockerCfg.DataRoot, "bots", sanitizePathSegment(e.dockerCfg.Name), "claude")
			live := []string{filepath.Join(botConfig, "skills")}
			live = append(live, findPluginSkillDirs(filepath.Join(botConfig, "plugins"))...)
			existing := registry.Dirs()
			seen := map[string]bool{}
			for _, d := range existing {
				seen[d] = true
			}
			for _, d := range live {
				if !seen[d] {
					existing = append(existing, d)
					seen[d] = true
				}
			}
			registry.SetDirs(existing)
		}
		return registry, nil
	}
	if agent == e.agent {
		return e.skills, nil
	}
	return NewSkillRegistry(), nil
}

func (e *Engine) skillsForMessage(p Platform, msg *Message) (*SkillRegistry, error) {
	agent, _, _, _, err := e.commandContextWithWorkspace(p, msg)
	if err != nil {
		return nil, err
	}
	return e.loadSkillsForAgent(agent)
}

func (e *Engine) skillsCardForSession(sessionKey string) *Card {
	p := e.platformForName(extractPlatformName(sessionKey))
	registry, err := e.skillsForMessage(p, &Message{SessionKey: sessionKey, Platform: p.Name()})
	if err != nil {
		return e.simpleCard(e.i18n.T(MsgCardTitleSkills), "purple", e.i18n.Tf(MsgWsResolutionError, err))
	}
	return e.renderSkillsCard(registry)
}
