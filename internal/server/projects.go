package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
)

func (s *Server) checkProjectSettings(base *config.Bundle, id string, ps *protocol.ProjectSettings) error {
	if err := ps.Validate(); err != nil {
		return err
	}
	_, err := s.effectiveBundle(base, id, *ps)
	return err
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
	out, code, err := s.applyProjectSettings(id, ps)
	if err != nil {
		httpErr(w, code, err.Error())
		return ps, false
	}
	return out, true
}

func (s *Server) applyProjectSettings(id string, ps protocol.ProjectSettings) (protocol.ProjectSettings, int, error) {
	s.mu.RLock()
	ent, ok := s.projects[id]
	s.mu.RUnlock()
	if !ok {
		return ps, 404, errors.New("unknown project " + id)
	}
	if ent.base == nil {
		msg := "project config is invalid on disk; fix project.yaml first"
		if ent.err != nil {
			msg += ": " + ent.err.Error()
		}
		return ps, 409, errors.New(msg)
	}
	if err := s.checkProjectSettings(ent.base, id, &ps); err != nil {
		return ps, 400, err
	}
	out, err := s.store.SetProjectSettings(id, ps)
	if err != nil {
		return ps, 500, err
	}
	s.log.Info("project settings saved", "project", id, "version", out.Version)
	s.reloadProject(id)
	return out, 0, nil
}

type projectEntry struct {
	origin     string
	root       string
	conflict   string
	feeWarning string
	bundle     *config.Bundle
	base       *config.Bundle
	err        error
}

type projectRoot struct{ origin, dir string }

func (s *Server) projectRoots() []projectRoot {
	roots := []projectRoot{{protocol.ProjectSourceLocal, s.cfg.ProjectsDir}}
	if s.src != nil {
		if d := s.src.root(); d != "" {
			roots = append(roots, projectRoot{s.src.kind(), d})
		}
	}
	return roots
}

func (s *Server) reloadProjects() {
	for _, r := range s.loadProjects() {
		s.report(r)
	}
}

func (s *Server) loadProjects() []errorReport {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	settings, err := s.store.AllProjectSettings()
	if err != nil {
		s.log.Error("read project settings; keeping the loaded projects", "err", err)
		return []errorReport{{Kind: reportProcess, Op: "read_project_settings", Message: err.Error()}}
	}
	var failures []errorReport
	next := map[string]projectEntry{}
	var srcIDs, conflicts []string
	for _, root := range s.projectRoots() {
		ids, err := engine.ProjectIDs(root.dir)
		if err != nil {
			if root.origin == protocol.ProjectSourceLocal {
				if s.src != nil && errors.Is(err, fs.ErrNotExist) {
					continue
				}
				s.log.Error("read projects dir", "err", err)
				return []errorReport{{Kind: reportProcess, Op: "read_projects_dir", Message: err.Error()}}
			}
			s.log.Error("read projects source dir", "err", err)
			s.mu.RLock()
			for id, e := range s.projects {
				if _, taken := next[id]; !taken && e.origin == root.origin {
					next[id] = e
					srcIDs = append(srcIDs, id)
				}
			}
			s.mu.RUnlock()
			continue
		}
		for _, id := range ids {
			if prev, taken := next[id]; taken {
				prev.conflict = fmt.Sprintf("id %s exists in the local projects_dir and in the external source; using the local one", id)
				next[id] = prev
				conflicts = append(conflicts, id)
				continue
			}
			ent, fail := s.loadProject(id, root, settings[id])
			if fail != nil {
				failures = append(failures, *fail)
			}
			next[id] = ent
			if root.origin != protocol.ProjectSourceLocal {
				srcIDs = append(srcIDs, id)
			}
		}
	}
	failures = append(failures, s.trackConflicts(next, conflicts)...)
	if s.src != nil {
		slices.Sort(srcIDs)
		s.src.setLoaded(srcIDs, conflicts)
	}
	return append(failures, s.installProjects(next)...)
}

func (s *Server) installProjects(next map[string]projectEntry) []errorReport {
	for id, e := range next {
		e.feeWarning = ""
		next[id] = e
	}
	failures := s.trackSubscriptionFees(next)
	failing := map[reportKey]bool{}
	for id, e := range next {
		if e.err != nil {
			failing[reportKey{id, e.err.Error()}] = true
		}
	}
	s.configErrs.keepOnly(failing)
	s.mu.Lock()
	s.projects = next
	s.mu.Unlock()
	if sig := projectsSig(next); sig != s.projSig {
		s.projSig = sig
		s.notifyProjects()
	}
	return failures
}

func (s *Server) trackConflicts(next map[string]projectEntry, ids []string) []errorReport {
	var out []errorReport
	now := s.opts.now()
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
		first, due := s.conflicts.see(id, now, s.configGrace())
		if first {
			s.log.Warn("project id in projects_dir and in projects_source; using the local one", "project", id)
		}
		if due {
			out = append(out, errorReport{Kind: reportProcess, Project: id, Op: "projects_source", Message: next[id].conflict})
		}
	}
	s.conflicts.keepOnly(seen)
	return out
}

type reportKey struct{ project, msg string }

func (s *Server) trackSubscriptionFees(next map[string]projectEntry) []errorReport {
	projects := map[string]usageProject{}
	for id, e := range next {
		if e.bundle != nil {
			projects[id] = newUsageProject(&e.bundle.Project)
		}
	}
	var out []errorReport
	now := s.opts.now()
	seen := map[reportKey]bool{}
	fees := subscriptionFees(projects)
	for _, sub := range slices.Sorted(maps.Keys(fees)) {
		byProject := fees[sub]
		distinct := distinctFees(byProject)
		if len(distinct) < 2 {
			continue
		}
		ids := slices.Sorted(maps.Keys(byProject))
		parts := make([]string, len(ids))
		for i, id := range ids {
			parts[i] = fmt.Sprintf("%s=%g", id, byProject[id])
		}
		msg := fmt.Sprintf("ai.subscription.id %s: projects declare different monthly_usd (%s); the usage report uses %g. Set the same value in all of them (or only in one)",
			sub, strings.Join(parts, ", "), distinct[len(distinct)-1])
		logged := false
		for _, id := range ids {
			e := next[id]
			e.feeWarning = msg
			next[id] = e
			k := reportKey{id, msg}
			seen[k] = true
			first, due := s.feeReports.see(k, now, s.configGrace())
			if first && !logged {
				logged = true
				s.log.Warn("projects sharing a subscription declare different monthly_usd", "subscription", sub, "fees", strings.Join(parts, ", "))
			}
			if due {
				out = append(out, errorReport{Kind: reportProcess, Project: id, Op: "subscription_fee", Message: msg})
			}
		}
	}
	s.feeReports.keepOnly(seen)
	return out
}

func projectsSig(ps map[string]projectEntry) string {
	var b strings.Builder
	for _, id := range slices.Sorted(maps.Keys(ps)) {
		e := ps[id]
		v := ""
		if e.bundle != nil {
			v = e.bundle.Version
		}
		es := ""
		if e.err != nil {
			es = e.err.Error()
		}
		fmt.Fprintf(&b, "%s|%s|%s|%s|%s|%s\n", id, e.origin, v, es, e.conflict, e.feeWarning)
	}
	return b.String()
}

func (s *Server) reloadProject(id string) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	s.mu.RLock()
	cur, known := s.projects[id]
	s.mu.RUnlock()
	root := projectRoot{protocol.ProjectSourceLocal, s.cfg.ProjectsDir}
	if known && cur.root != "" {
		root = projectRoot{cur.origin, cur.root}
	}
	if st, err := os.Stat(filepath.Join(root.dir, id)); err != nil || !st.IsDir() {
		return
	}
	ps, err := s.store.ProjectSettings(id)
	if err != nil {
		s.log.Error("read project settings", "project", id, "err", err)
		return
	}
	ent, fail := s.loadProject(id, root, ps)
	ent.conflict = cur.conflict
	s.mu.RLock()
	next := maps.Clone(s.projects)
	s.mu.RUnlock()
	next[id] = ent
	reports := s.installProjects(next)
	if fail != nil {
		reports = append(reports, *fail)
	}
	for _, r := range reports {
		s.report(r)
	}
}

func (s *Server) loadProject(id string, root projectRoot, ps protocol.ProjectSettings) (projectEntry, *errorReport) {
	base, err := engine.LoadProject(root.dir, id)
	if err == nil {
		err = s.checkHosts(base)
	}
	var b *config.Bundle
	if err == nil {
		if b, err = s.effectiveBundle(base, id, ps); err != nil {
			err = fmt.Errorf("project settings (dashboard): %w", err)
		}
	} else {
		base = nil
	}
	s.mu.RLock()
	prev, had := s.projects[id]
	s.mu.RUnlock()
	if err != nil {
		ent := projectEntry{origin: root.origin, root: root.dir, err: err, base: base}
		var fail *errorReport
		if _, due := s.configErrs.see(reportKey{id, err.Error()}, s.opts.now(), s.configGrace()); due {
			msg := "project config invalid: " + err.Error()
			if config.IsUnknownFieldErr(err) {
				msg += fmt.Sprintf(" (persisted for %s; unknown field: the running binary may be older than the config — rebuild/restart, e.g. scripts/local.sh down && scripts/local.sh up)", s.configGrace())
			}
			fail = &errorReport{Kind: reportProcess, Project: id, Op: "project_config", Message: msg}
		}
		if had && prev.bundle != nil {
			s.log.Error("project config invalid; keeping last good version", "project", id, "err", err)
			ent.bundle = prev.bundle
		}
		return ent, fail
	}
	if !had || prev.bundle == nil || prev.bundle.Version != b.Version {
		s.log.Info("project loaded", "project", id, "version", b.Version)
	}
	return projectEntry{origin: root.origin, root: root.dir, bundle: b, base: base}, nil
}

func (s *Server) checkBundle(b *config.Bundle, id string) error {
	if err := engine.CheckBundle(b, id); err != nil {
		return err
	}
	return s.checkHosts(b)
}

func (s *Server) checkHosts(b *config.Bundle) error {
	known := s.knownWorker
	if err := config.CheckHosts(b.Project.Hosts, known); err != nil {
		return fmt.Errorf("hosts: %w (server.yaml workers or paired workers)", err)
	}
	for _, h := range b.Project.Health {
		if err := config.CheckHosts(h.Hosts, known); err != nil {
			return fmt.Errorf("health %s: %w (server.yaml workers or paired workers)", h.Name, err)
		}
	}
	for _, h := range b.Project.HostSetup {
		if err := config.CheckHosts(h.Hosts, known); err != nil {
			return fmt.Errorf("host_setup %s: %w (server.yaml workers or paired workers)", h.Name, err)
		}
	}
	return nil
}

func (s *Server) effectiveBundle(base *config.Bundle, id string, ps protocol.ProjectSettings) (*config.Bundle, error) {
	b, err := base.WithSettings(ps)
	if err != nil || b == base {
		return b, err
	}
	return b, s.checkBundle(b, id)
}

func (s *Server) bundle(id string) (*config.Bundle, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.projects[id]
	return e.bundle, ok && e.bundle != nil
}

func (s *Server) projectIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make([]string, 0, len(s.projects))
	for id := range s.projects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (s *Server) hBundle(w http.ResponseWriter, r *http.Request) {
	b, ok := s.assigned(workerID(r), r.PathValue("project"))
	if !ok {
		httpErr(w, 403, "project not assigned to this worker")
		return
	}
	writeJSON(w, protocol.BundleResponse{Version: b.Version, Files: b.Files})
}

func (s *Server) hProjects(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.AllProjectSettings()
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	now := s.opts.now()
	pings := s.pingStatuses(now)
	quotas := s.quotaStates(s.projectIDs(), func(sub string) *quota.State {
		q := s.subscriptionQuota(sub, now)
		q.Spent = nil
		return &q
	})
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []protocol.ProjectInfo{}
	for _, id := range slices.Sorted(maps.Keys(s.projects)) {
		e := s.projects[id]
		pi := protocol.ProjectInfo{ID: id, Source: e.origin, Conflict: e.conflict, SubscriptionWarning: e.feeWarning}
		if e.err != nil {
			pi.Error = e.err.Error()
		}
		if b := e.bundle; b != nil {
			p := b.Project
			pi.Name, pi.Version, pi.Tracker, pi.Hosts, pi.Provider = p.Name, b.Version, p.Tracker.Type, p.Hosts, p.AI.Provider
			pi.Ingest = p.Ingest.Enabled
			pi.Autopilot = p.Autopilot.Enabled
			pi.ExternalWrites = p.ExternalWrites.Summary()
			pi.CloseTransition = p.Tracker.CloseTransition()
			for _, rc := range p.Repos {
				pi.Repos = append(pi.Repos, rc.Name)
			}
			pi.MCPServers = slices.Sorted(maps.Keys(p.AI.MCPServers))
			if wf := b.Workflows[p.Workflow]; wf != nil {
				pi.Workflow = wf.Steps
			}
			pi.Effective = projectFields(&b.Project)
		}
		if e.base != nil {
			pi.Base = projectFields(&e.base.Project)
		}
		pi.Settings = settings[id]
		pi.Ping = pings[id]
		pi.Quota = quotas[id]
		if pi.Counts, err = s.store.StatusCounts(id); err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		out = append(out, pi)
	}
	writeJSON(w, out)
}
