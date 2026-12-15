package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// validateProjectSettings checks dashboard/CLI input on its own (ranges,
// hosts, skills, MCP); the caller then builds the effective bundle.
func (s *Server) validateProjectSettings(ps *protocol.ProjectSettings) error {
	ps.Normalize()
	if ps.Hosts != nil {
		hs := slices.Compact(slices.Sorted(slices.Values(*ps.Hosts)))
		for _, h := range hs {
			if _, ok := s.cfg.Workers[h]; !ok {
				return fmt.Errorf("hosts: unknown worker %q (server.yaml workers)", h)
			}
		}
		if hs == nil {
			hs = []string{}
		}
		ps.Hosts = &hs
	}
	if a := ps.AI; a != nil && a.Timeout != nil && *a.Timeout <= 0 {
		return fmt.Errorf("ai.timeout must be > 0")
	}
	if a := ps.AI; a != nil && a.Quota != nil {
		q := a.Quota
		for k, v := range map[string]*float64{"max_5h_pct": q.Max5hPct, "max_7d_pct": q.Max7dPct} {
			if v != nil && (*v < 0 || *v > 100) {
				return fmt.Errorf("ai.quota.%s must be in (0,100] (0 = no cap)", k)
			}
		}
		if q.BudgetUSDPerDay != nil && *q.BudgetUSDPerDay < 0 {
			return fmt.Errorf("ai.quota.budget_usd_per_day must be >= 0")
		}
	}
	if i := ps.Intake; i != nil {
		if i.MaxConcurrent != nil && (*i.MaxConcurrent < 1 || *i.MaxConcurrent > 50) {
			return fmt.Errorf("intake.max_concurrent must be between 1 and 50")
		}
		if i.Interval != nil && i.Interval.D() < 30*time.Second {
			return fmt.Errorf("intake.interval must be >= 30s")
		}
	}
	if a := ps.Autopilot; a != nil {
		for k, v := range map[string]*int{"max_active_tasks": a.MaxActiveTasks, "max_tasks_per_cycle": a.MaxTasksPerCycle, "max_tasks_per_day": a.MaxTasksPerDay} {
			if v != nil && *v < 0 {
				return fmt.Errorf("autopilot.%s must be >= 0", k)
			}
		}
		if a.MaxUsagePct != nil && (*a.MaxUsagePct < 0 || *a.MaxUsagePct > 100) {
			return fmt.Errorf("autopilot.max_usage_pct must be between 0 and 100")
		}
		if a.BudgetUSDPerDay != nil && *a.BudgetUSDPerDay < 0 {
			return fmt.Errorf("autopilot.budget_usd_per_day must be >= 0")
		}
		if a.IdleInterval != nil && *a.IdleInterval <= 0 {
			return fmt.Errorf("autopilot.idle_interval must be > 0")
		}
	}
	if w := ps.ExternalWrites; w != nil {
		switch w.Mode {
		case "", "all", "internal":
		default:
			return fmt.Errorf("external_writes.mode must be all or internal")
		}
	}
	return validateExtras(ps.Skills, ps.MCPServers, "mcp_servers")
}

// hProjectSettings replaces (PUT) or clears (DELETE) a project's overrides
// of its project.yaml. The server applies them at once; workers get them in
// the bundle on their next heartbeat.
func (s *Server) hProjectSettings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.RLock()
	ent, ok := s.projects[id]
	s.mu.RUnlock()
	if r.Method == http.MethodDelete {
		// Orphaned settings (project gone from disk) can still be cleared.
		if _, err := s.store.SetProjectSettings(id, protocol.ProjectSettings{}); err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		s.log.Info("project settings cleared", "project", id)
		s.reloadProject(id)
		writeJSON(w, protocol.ProjectSettings{})
		return
	}
	if !ok {
		httpErr(w, 404, "unknown project "+id)
		return
	}
	if ent.base == nil {
		msg := "project config is invalid on disk; fix project.yaml first"
		if ent.err != nil {
			msg += ": " + ent.err.Error()
		}
		httpErr(w, 409, msg)
		return
	}
	var ps protocol.ProjectSettings
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ps); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if err := s.validateProjectSettings(&ps); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if _, err := s.effectiveBundle(ent.base, id, ps); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	out, err := s.store.SetProjectSettings(id, ps)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	s.log.Info("project settings saved", "project", id, "version", out.Version)
	s.reloadProject(id)
	writeJSON(w, out)
}
