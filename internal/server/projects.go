package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
)

func (s *Server) checkProjectSettings(base *config.Bundle, id string, ps *protocol.ProjectSettings) error {
	ps.Normalize()
	if ps.Hosts != nil {
		hs := slices.Compact(slices.Sorted(slices.Values(*ps.Hosts)))
		hs = textutil.NonNil(hs)
		ps.Hosts = &hs
	}
	if err := config.ValidateExtras(ps.Skills, ps.MCPServers); err != nil {
		return err
	}
	b, err := s.effectiveBundle(base, id, *ps)
	if err != nil {
		return err
	}
	if ps.Autopilot != nil {
		if err := b.Project.Autopilot.AutopilotLimits.Validate(); err != nil {
			return fmt.Errorf("autopilot: %w", err)
		}
	}
	return nil
}

func projectFields(p *config.Project) *protocol.ProjectConfigFields {
	ping := config.PingConfig{Times: []string{}, TZ: p.AI.Ping.Zone()}
	if c := p.AI.Ping; c != nil {
		ping.Enabled = c.Enabled
		ping.Times = append(ping.Times, c.Times...)
	}
	skip := p.AI.Ping.SkipActive()
	ping.SkipIfActive = &skip
	f := &protocol.ProjectConfigFields{
		Hosts: append([]string{}, p.Hosts...),
		AI: protocol.ProjectAIFields{Model: p.AI.Model, FallbackModel: p.AI.FallbackModel, Timeout: p.AI.Timeout,
			Ping: ping, Quota: p.AI.Quota},
		Intake: p.Intake,
		Ingest: protocol.ProjectIngestFields{Enabled: p.Ingest.Enabled, StartRun: p.Ingest.StartRun,
			ReviewSpec: p.Ingest.ReviewSpecEnabled()},
		Autopilot:      protocol.ProjectAutopilotFields{Enabled: p.Autopilot.Enabled, AutopilotLimits: p.Autopilot.AutopilotLimits},
		ExternalWrites: p.ExternalWrites,
		MCPServers:     p.AI.MCPServers,
	}
	for _, s := range p.Skills {
		f.Skills = append(f.Skills, s.Name)
	}
	return f
}

func (s *Server) hProjectSettings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if r.Method == http.MethodDelete {
		if _, err := s.store.SetProjectSettings(id, protocol.ProjectSettings{}); err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		s.log.Info("project settings cleared", "project", id)
		s.reloadProject(id)
		writeJSON(w, protocol.ProjectSettings{})
		return
	}
	var ps protocol.ProjectSettings
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ps); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if out, ok := s.saveProjectSettings(w, id, ps); ok {
		writeJSON(w, out)
	}
}

func (s *Server) saveProjectSettings(w http.ResponseWriter, id string, ps protocol.ProjectSettings) (protocol.ProjectSettings, bool) {
	s.mu.RLock()
	ent, ok := s.projects[id]
	s.mu.RUnlock()
	if !ok {
		httpErr(w, 404, "unknown project "+id)
		return ps, false
	}
	if ent.base == nil {
		msg := "project config is invalid on disk; fix project.yaml first"
		if ent.err != nil {
			msg += ": " + ent.err.Error()
		}
		httpErr(w, 409, msg)
		return ps, false
	}
	if err := s.checkProjectSettings(ent.base, id, &ps); err != nil {
		httpErr(w, 400, err.Error())
		return ps, false
	}
	out, err := s.store.SetProjectSettings(id, ps)
	if err != nil {
		httpErr(w, 500, err.Error())
		return ps, false
	}
	s.log.Info("project settings saved", "project", id, "version", out.Version)
	s.reloadProject(id)
	return out, true
}
