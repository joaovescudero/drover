package server

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/quota"
	"github.com/joaovescudero/drover/internal/store"
	"github.com/joaovescudero/drover/internal/textutil"
)

const (
	failPauseAfter = 3
	taskDay        = 24 * time.Hour
)

type quotaState struct {
	ok       bool
	reason   string // quota | quota_unknown
	detail   string
	source   string
	pct      float64
	resetsAt time.Time
}

func blockingStatus(status string) bool {
	return status == model.UsageRejected || status == model.UsageAllowedWarning
}

func checkQuota(lim config.AutopilotLimits, sq quota.State, costToday float64, now time.Time) quotaState {
	q := quotaState{ok: true, source: quota.SourceUnknown}
	known := false
	var statusReset time.Time
	for _, w := range []quota.Window{sq.FiveHour, sq.SevenDay} {
		if !w.Known {
			continue
		}
		if !known || w.Pct > q.pct {
			q.pct, q.resetsAt = w.Pct, w.ResetsAt
		}
		known, q.source = true, quota.SourceSubscription
		if q.ok && blockingStatus(w.Status) {
			q.ok, q.detail = false, fmt.Sprintf("provider status %s (%.0f%% used)", w.Status, w.Pct)
			statusReset = w.ResetsAt
		}
	}
	if !q.ok {
		q.resetsAt = statusReset
	}
	if q.ok && known && q.pct >= lim.MaxUsagePct {
		q.ok, q.detail = false, fmt.Sprintf("%.0f%% used ≥ limit %.0f%%", q.pct, lim.MaxUsagePct)
	}
	if u := sq.Usage; q.ok && u != nil && !quota.Expired(u, u.ResetsAt, now) && blockingStatus(u.Status) {
		known, q.source = true, quota.SourceSubscription
		q.ok, q.detail, q.resetsAt = false, "provider status "+u.Status, u.ResetsAt
	}
	if lim.BudgetUSDPerDay > 0 {
		if !known {
			q.source = quota.SourceBudget
		}
		known = true
		if q.ok && costToday >= lim.BudgetUSDPerDay {
			q.ok, q.detail = false, fmt.Sprintf("$%.2f spent in 24h ≥ budget $%.2f", costToday, lim.BudgetUSDPerDay)
			q.resetsAt = time.Time{}
		}
	}
	if !known && sq.Budget != nil && sq.Budget.Active {
		known, q.source = true, quota.SourceBudget
	}
	if !known {
		return quotaState{ok: false, reason: protocol.ReasonQuotaUnknown, source: quota.SourceUnknown,
			detail: "no usage % from the provider and budget_usd_per_day is 0: set a budget or use a subscription login"}
	}
	if q.ok && sq.Blocked {
		q.ok, q.detail, q.resetsAt = false, sq.Detail, sq.Until
	}
	if !q.ok {
		q.reason = protocol.ReasonQuota
	}
	return q
}

func recordable(reason string) bool {
	return reason == protocol.ReasonQuota || reason == protocol.ReasonQuotaUnknown || reason == protocol.ReasonTaskLimit
}

func (s *Server) autopilotStatus(p *config.Project) (protocol.AutopilotStatus, error) {
	a := p.Autopilot
	now := s.opts.now()
	out := protocol.AutopilotStatus{Project: p.ID, Enabled: a.Enabled, Limits: a.AutopilotLimits}
	c, err := readLimits(s.store, p.ID, now)
	if err != nil {
		return out, err
	}
	st := c.state
	sq := s.subscriptionQuota(p.SubscriptionID(), now)
	out.Paused, out.PausedReason, out.RunNow, out.Usage = st.Paused, st.PausedReason, st.RunNow, sq.Usage
	out.CostToday, out.Active, out.Today = c.cost, c.active, c.today
	q := checkQuota(out.Limits, sq, out.CostToday, now)
	out.UsagePct, out.QuotaSource = q.pct, q.source
	block := func(reason, detail string, next time.Time) (protocol.AutopilotStatus, error) {
		out.Reason, out.Detail = reason, detail
		if !next.IsZero() {
			out.NextAt = &next
		}
		return out, nil
	}
	if !a.Enabled {
		return block(protocol.ReasonDisabled, "autopilot.enabled is false", time.Time{})
	}
	if st.Paused {
		return block(protocol.ReasonPaused, st.PausedReason, time.Time{})
	}
	running, err := s.store.RunningCycle(p.ID)
	if err != nil {
		return out, err
	}
	if running != nil {
		return block(protocol.ReasonRunning, "cycle "+running.ID+" on "+running.WorkerID, time.Time{})
	}
	last, err := s.store.LastFinishedCycle(p.ID)
	if err != nil {
		return out, err
	}
	if last != nil {
		open, err := s.store.CycleOpenTasks(last.ID)
		if err != nil {
			return out, err
		}
		if open > 0 {
			return block(protocol.ReasonWaitingTasks, fmt.Sprintf("%d task(s) from cycle %s not finished", open, last.ID), time.Time{})
		}
		tasks, err := s.store.CycleTasks(last.ID)
		if err != nil {
			return out, err
		}
		if (last.Status == protocol.CycleFailed || len(tasks) == 0) && !st.RunNow {
			next := last.FinishedAt.Add(out.Limits.IdleInterval.D())
			if now.Before(next) {
				why := "last cycle found nothing"
				if last.Status == protocol.CycleFailed {
					why = "last cycle failed"
				}
				return block(protocol.ReasonIdle, why, next)
			}
		}
	}
	if reason, detail, next := guards(out.Limits, q, out.Active, out.Today); reason != "" {
		return block(reason, detail, next)
	}
	out.Due = true
	return out, nil
}

func guards(lim config.AutopilotLimits, q quotaState, active, today int) (string, string, time.Time) {
	if !q.ok {
		return q.reason, q.detail, q.resetsAt
	}
	if active >= lim.MaxActiveTasks {
		return protocol.ReasonTaskLimit, fmt.Sprintf("%d autopilot task(s) active ≥ max_active_tasks %d", active, lim.MaxActiveTasks), time.Time{}
	}
	if today >= lim.MaxTasksPerDay {
		return protocol.ReasonTaskLimit, fmt.Sprintf("%d task(s) created in 24h ≥ max_tasks_per_day %d", today, lim.MaxTasksPerDay), time.Time{}
	}
	return "", "", time.Time{}
}

type limitReader interface {
	GetAutopilotState(project string) (*store.AutopilotState, error)
	ProjectCostSince(project string, t time.Time) (float64, error)
	AutopilotActive(project string) (int, error)
	AutopilotCreatedSince(project string, t time.Time) (int, error)
}

type limitCounts struct {
	state  *store.AutopilotState
	cost   float64
	active int
	today  int
}

func readLimits(db limitReader, project string, now time.Time) (limitCounts, error) {
	var c limitCounts
	var err error
	if c.state, err = db.GetAutopilotState(project); err != nil {
		return c, err
	}
	if c.cost, err = db.ProjectCostSince(project, now.Add(-quota.BudgetWindow)); err != nil {
		return c, err
	}
	if c.active, err = db.AutopilotActive(project); err != nil {
		return c, err
	}
	c.today, err = db.AutopilotCreatedSince(project, now.Add(-taskDay))
	return c, err
}

func recheck(db limitReader, p *config.Project, lim config.AutopilotLimits, sq quota.State, now time.Time) (reason, detail string, err error) {
	c, err := readLimits(db, p.ID, now)
	if err != nil {
		return "", "", err
	}
	reason, detail, _ = guards(lim, checkQuota(lim, sq, c.cost, now), c.active, c.today)
	return reason, detail, nil
}

func (s *Server) recordSkip(project string, st protocol.AutopilotStatus) {
	if !recordable(st.Reason) {
		return
	}
	if err := s.store.RecordSkip(project, st.Reason, st.Detail); err != nil {
		s.log.Error("autopilot: record skipped cycle", "project", project, "err", err)
	}
}

func (s *Server) heartbeatAutopilot(owned []string, resp *protocol.HeartbeatResponse) {
	for _, p := range owned {
		b, ok := s.bundle(p)
		if !ok || !b.Project.Autopilot.Enabled {
			continue
		}
		st, err := s.autopilotStatus(&b.Project)
		if err != nil {
			s.log.Error("autopilot status", "project", p, "err", err)
			continue
		}
		if st.Due {
			resp.Autopilot = append(resp.Autopilot, p)
			continue
		}
		s.recordSkip(p, st)
		if st.Reason == protocol.ReasonQuotaUnknown && st.Usage == nil && b.Project.AI.Provider == config.ProviderClaudeCode {
			resp.UsageProbe = append(resp.UsageProbe, p)
		}
	}
}

func (s *Server) hAutopilotClaim(w http.ResponseWriter, r *http.Request) {
	id, p := workerID(r), r.PathValue("project")
	b, ok := s.assigned(id, p)
	if ok && b.Project.Autopilot.Enabled {
		owned, err := s.ownedProjects(id, []string{p})
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		ok = len(owned) == 1
	}
	if !ok || !b.Project.Autopilot.Enabled {
		httpErr(w, 403, "autopilot of this project is not owned by this worker")
		return
	}
	st, err := s.autopilotStatus(&b.Project)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if !st.Due {
		s.recordSkip(p, st)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	recent, err := s.store.RecentFindings(p, s.opts.now().Add(-b.Project.Autopilot.DedupeWindow.D()), 100)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	c, err := s.store.ClaimCycle(p, id, store.CycleLease)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if c == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := s.store.SetAutopilotRunNow(p, false); err != nil {
		s.log.Error("autopilot: clear run now", "project", p, "err", err)
	}
	lim := st.Limits
	max := min(lim.MaxTasksPerCycle, lim.MaxActiveTasks-st.Active, lim.MaxTasksPerDay-st.Today)
	s.log.Info("autopilot cycle started", "project", p, "cycle", c.ID, "worker", id, "max", max)
	writeJSON(w, protocol.AutopilotClaim{Cycle: c, Max: max, Recent: recent})
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

func normTitle(s string) string {
	s = textutil.FoldAccents(strings.ToLower(s))
	return strings.TrimSpace(nonAlnum.ReplaceAllString(s, " "))
}

func normFingerprint(fp, titleNorm string) string {
	fp = strings.ToLower(strings.TrimSpace(fp))
	if fp == "" {
		return "title:" + titleNorm
	}
	if len(fp) > 200 {
		fp = fp[:200]
	}
	return fp
}

func (s *Server) hAutopilotResult(w http.ResponseWriter, r *http.Request) {
	var res protocol.AutopilotResult
	if err := decode(r, &res); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	c, err := s.store.GetCycle(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, err.Error())
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if c.WorkerID != workerID(r) || c.Status != protocol.CycleRunning {
		httpErr(w, 409, "cycle not running on this worker")
		return
	}
	if err := s.store.SetUsage(c.Project, res.Usage); err != nil {
		s.log.Warn("autopilot usage reading not stored", "cycle", c.ID, "err", err)
	}
	if err := s.store.AddCalls(c.ID, c.Project, c.WorkerID, res.Calls); err != nil {
		s.log.Warn("autopilot usage not stored", "cycle", c.ID, "err", err)
	}
	b, ok := s.bundle(c.Project)
	if res.Error == "" && !ok {
		res.Error = "project config not loaded on the control plane"
	}
	if res.Error != "" {
		if err := s.store.FailCycle(c.ID, c.WorkerID, res.Summary, res.Error, res.Findings, res.CostUSD); errors.Is(err, store.ErrNotFound) {
			httpErr(w, 409, err.Error())
			return
		} else if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		s.log.Warn("autopilot cycle failed", "project", c.Project, "cycle", c.ID, "err", res.Error)
		s.maybeAutoPause(c.Project, res.Error)
		w.WriteHeader(204)
		return
	}
	p := &b.Project
	lim := p.Autopilot.AutopilotLimits
	now := s.opts.now()
	sq := s.subscriptionQuota(p.SubscriptionID(), now)
	since := now.Add(-p.Autopilot.DedupeWindow.D())
	labels := p.Autopilot.Labels
	var created, dups, blocked int
	err = s.store.CompleteCycle(c.ID, c.WorkerID, res.CostUSD, func(tx *store.CycleTx) (string, []protocol.AutopilotFinding, error) {
		findings := append([]protocol.AutopilotFinding(nil), res.Findings...)
		created, dups, blocked = 0, 0, 0
		var blockReason string
		for i := range findings {
			f := &findings[i]
			f.Title, f.Briefing = strings.TrimSpace(f.Title), strings.TrimSpace(f.Briefing)
			if f.Briefing == "" {
				f.Outcome = protocol.OutcomeInvalid
				continue
			}
			if f.Title == "" {
				f.Title = ingestTitle(f.Briefing)
			}
			tn := normTitle(f.Title)
			fp := normFingerprint(f.Fingerprint, tn)
			if dup, err := tx.FindingDuplicate(p.ID, fp, tn, since); err != nil {
				return "", nil, err
			} else if dup {
				f.Outcome = protocol.OutcomeDuplicate
				dups++
				continue
			}
			if created >= lim.MaxTasksPerCycle {
				f.Outcome = protocol.OutcomeOverLimit
				blocked++
				continue
			}
			if reason, detail, err := recheck(tx, p, lim, sq, now); err != nil {
				return "", nil, err
			} else if reason != "" {
				f.Outcome = protocol.OutcomeBlocked + ":" + reason
				blocked++
				blockReason = reason + " (" + detail + ")"
				continue
			}
			if f.Repo != "" {
				if _, ok := p.Repo(f.Repo); !ok {
					f.Repo = ""
				}
			}
			id, err := tx.CreateIngest(p.ID, f.Title, autopilotBriefing(f, c.ID), labels, f.Repo)
			if err != nil {
				return "", nil, err
			}
			if err := tx.AddFinding(p.ID, fp, f.Title, tn, id); err != nil {
				return "", nil, err
			}
			f.Outcome, f.IngestID = protocol.OutcomeCreated, id
			created++
		}
		summary := fmt.Sprintf("%d suggestion(s): %d task(s) created, %d duplicate(s)", len(findings), created, dups)
		if blocked > 0 {
			summary += fmt.Sprintf(", %d blocked by limit", blocked)
			if blockReason != "" {
				summary += ": " + blockReason
			}
		}
		if strings.TrimSpace(res.Summary) != "" {
			summary += "\n" + strings.TrimSpace(res.Summary)
		}
		return summary, findings, nil
	})
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 409, "cycle not running on this worker")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	s.log.Info("autopilot cycle done", "project", p.ID, "cycle", c.ID, "created", created, "duplicates", dups, "blocked", blocked)
	w.WriteHeader(204)
}

func (s *Server) maybeAutoPause(project, lastErr string) {
	streak, err := s.store.FailedStreak(project, failPauseAfter)
	if err == nil && streak {
		s.log.Warn("autopilot paused after repeated failures", "project", project)
		err = s.store.SetAutopilotPaused(project, true, fmt.Sprintf("paused automatically: %d cycles failed in a row (last: %s)", failPauseAfter, textutil.Truncate(lastErr, 300)))
	}
	if err != nil {
		s.log.Error("autopilot: auto pause", "project", project, "err", err)
	}
}

func autopilotBriefing(f *protocol.AutopilotFinding, cycleID string) string {
	var meta []string
	for _, kv := range [][2]string{{"category", f.Category}, {"priority", f.Priority}, {"repo", f.Repo}} {
		if strings.TrimSpace(kv[1]) != "" {
			meta = append(meta, kv[0]+": "+strings.TrimSpace(kv[1]))
		}
	}
	return f.Briefing + "\n\n---\n_🤖 Found by autopilot (cycle " + cycleID + ")" +
		func() string {
			if len(meta) == 0 {
				return ""
			}
			return " · " + strings.Join(meta, " · ")
		}() + "._"
}

func (s *Server) hAutopilotList(w http.ResponseWriter, r *http.Request) {
	want := r.URL.Query().Get("project")
	out := []protocol.AutopilotStatus{}
	for _, id := range s.projectIDs() {
		if want != "" && id != want {
			continue
		}
		b, ok := s.bundle(id)
		if !ok || (!b.Project.Autopilot.Enabled && want == "") {
			continue
		}
		st, err := s.autopilotStatus(&b.Project)
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		st.YAMLLimits, st.Sources = s.limitSources(id, b)
		cycles, err := s.store.ListCycles(id, 20)
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		st.Cycles = textutil.NonNil(cycles)
		out = append(out, st)
	}
	writeJSON(w, out)
}

func (s *Server) autopilotProject(w http.ResponseWriter, r *http.Request) (*config.Bundle, bool) {
	b, ok := s.bundle(r.PathValue("project"))
	if !ok {
		httpErr(w, 404, "unknown project")
		return nil, false
	}
	if !b.Project.Autopilot.Enabled {
		httpErr(w, 400, "autopilot is not enabled for this project (autopilot.enabled in project.yaml)")
		return nil, false
	}
	return b, true
}

func (s *Server) hAutopilotAction(w http.ResponseWriter, r *http.Request) {
	b, ok := s.autopilotProject(w, r)
	if !ok {
		return
	}
	p := b.Project.ID
	var err error
	switch r.PathValue("action") {
	case "run":
		var st *store.AutopilotState
		if st, err = s.store.GetAutopilotState(p); err == nil && st.Paused {
			httpErr(w, 409, "autopilot is paused: resume it first")
			return
		}
		if err == nil {
			err = s.store.SetAutopilotRunNow(p, true)
		}
	case "pause":
		err = s.store.SetAutopilotPaused(p, true, "paused manually")
	case "resume":
		err = s.store.SetAutopilotPaused(p, false, "")
	default:
		httpErr(w, 404, "unknown action")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(204)
}

func (s *Server) hAutopilotLimits(w http.ResponseWriter, r *http.Request) {
	b, ok := s.autopilotProject(w, r)
	if !ok {
		return
	}
	var in config.LimitOverrides
	if r.Method != http.MethodDelete {
		if err := decode(r, &in); err != nil {
			httpErr(w, 400, err.Error())
			return
		}
	}
	id := b.Project.ID
	ps, err := s.store.ProjectSettings(id)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	ps.SetLimits(in, r.Method == http.MethodDelete)
	if _, ok := s.saveProjectSettings(w, id, ps); ok {
		w.WriteHeader(204)
	}
}

func (s *Server) limitSources(id string, b *config.Bundle) (config.AutopilotLimits, map[string]string) {
	s.mu.RLock()
	base := s.projects[id].base
	s.mu.RUnlock()
	yaml := b.Project.Autopilot.AutopilotLimits
	if base != nil {
		yaml = base.Project.Autopilot.AutopilotLimits
	}
	_, src := yaml.Merge(b.LimitOverrides())
	return yaml, src
}
