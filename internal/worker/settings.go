package worker

import (
	"maps"
	"slices"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/workspace"
)

func on(b *bool) bool { return b == nil || *b }

func baseConfig(cfg *Config) protocol.WorkerConfig {
	return protocol.WorkerConfig{Capacity: cfg.Capacity, AgentSlots: cfg.AgentSlots,
		KeepAwake: on(cfg.KeepAwake), AutoUpdate: on(cfg.AutoUpdate),
		Projects: textutil.NonNil(slices.Clone(cfg.Projects))}
}

func effectiveConfig(base protocol.WorkerConfig, ws *protocol.WorkerSettings) (protocol.WorkerConfig, agent.Extras) {
	c := base
	override(&c.Capacity, ws.Capacity)
	override(&c.AgentSlots, ws.AgentSlots)
	override(&c.KeepAwake, ws.KeepAwake)
	override(&c.AutoUpdate, ws.AutoUpdate)
	if ws.Projects != nil {
		c.Projects = textutil.NonNil(slices.Clone(*ws.Projects))
	}
	e := agent.Extras{Skills: slices.Clone(ws.Skills), MCPServers: maps.Clone(ws.MCPServers)}
	for _, s := range ws.Skills {
		if !s.Disabled {
			c.Skills = append(c.Skills, s.Name)
		}
	}
	c.MCPServers = slices.Sorted(maps.Keys(ws.MCPServers))
	c.SettingsVersion = ws.Version
	return c, e
}

func override[T any](dst *T, v *T) {
	if v != nil {
		*dst = *v
	}
}

func (w *Worker) applySettings(ws *protocol.WorkerSettings) {
	if ws == nil {
		ws = &protocol.WorkerSettings{}
	}
	c, e := effectiveConfig(w.base, ws)
	w.mu.Lock()
	changed := w.eff.SettingsVersion != c.SettingsVersion
	w.eff, w.extras = c, e
	w.mu.Unlock()
	if changed {
		w.slots.setLimit(c.AgentSlots)
		w.log.Info("worker settings applied", "version", c.SettingsVersion, "capacity", c.Capacity, "agent_slots", c.AgentSlots)
	}
}

func (w *Worker) config() protocol.WorkerConfig {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.eff
}

func (w *Worker) hostExtras() agent.Extras {
	w.mu.Lock()
	e := w.extras
	w.mu.Unlock()
	e.SkillsCache = workspace.HostSkillsSrc(w.cfg.DataDir)
	return e
}
