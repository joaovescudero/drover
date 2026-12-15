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
)

const (
	cycleLease      = 2 * time.Minute // autopilot cycle lease, renewed by heartbeats
	failPauseAfter  = 3               // consecutive failed cycles before automatic pause
	usageStaleAfter = 5 * time.Hour   // a reading without resetsAt is trusted this long
)

// ------------------------------------------------------------------ guards

// quotaState is the outcome of the quota guard.
type quotaState struct {
	ok       bool
	reason   string // quota | quota_unknown
	detail   string
	source   string // subscription | budget | unknown
	pct      float64
	resetsAt time.Time
}

func blockingStatus(s string) bool { return s == "rejected" || s == "allowed_warning" }

// checkQuota compares the latest usage reading (and/or the USD budget) with
// the limits. A reading is valid until its window resets; after that it
// counts as 0% until a new one arrives. Without a % reading and without a
// budget the quota is unknown and the autopilot must not run.
func checkQuota(lim config.AutopilotLimits, u *model.Usage, costToday float64, now time.Time) quotaState {
	q := quotaState{ok: true, source: "unknown"}
	known := false
	if u != nil {
		expired := (!u.ResetsAt.IsZero() && !now.Before(u.ResetsAt)) ||
			(u.ResetsAt.IsZero() && now.Sub(u.At) > usageStaleAfter)
		if !expired {
			q.resetsAt = u.ResetsAt
		}
		switch {
		case u.HasPct:
			known, q.source = true, "subscription"
			if !expired {
				q.pct = u.Pct
				if blockingStatus(u.Status) {
					q.ok, q.detail = false, fmt.Sprintf("provider status %s (%.0f%% used)", u.Status, u.Pct)
				} else if u.Pct >= lim.MaxUsagePct {
					q.ok, q.detail = false, fmt.Sprintf("%.0f%% used ≥ limit %.0f%%", u.Pct, lim.MaxUsagePct)
				}
			}
		case !expired && blockingStatus(u.Status):
			known, q.source = true, "subscription"
			q.ok, q.detail = false, "provider status "+u.Status
		}
	}
	if lim.BudgetUSDPerDay > 0 {
		if !known {
			q.source = "budget"
		}
		known = true
		if q.ok && costToday >= lim.BudgetUSDPerDay {
			q.ok, q.detail = false, fmt.Sprintf("$%.2f spent in 24h ≥ budget $%.2f", costToday, lim.BudgetUSDPerDay)
			q.resetsAt = time.Time{}
		}
	}
	if !known {
		return quotaState{ok: false, reason: protocol.ReasonQuotaUnknown, source: "unknown",
			detail: "no usage % from the provider and budget_usd_per_day is 0: set a budget or use a subscription login"}
	}
	if !q.ok {
		q.reason = protocol.ReasonQuota
	}
	return q
}

// withCaps adds the subscription's ai.quota (sq, evaluated on the
// subscription's merged reading and the whole subscription's spend) to the
// autopilot quota guard: the autopilot's own limits (max_usage_pct and its
// budget on the project's cost) still apply, and a subscription held back
// by its window caps or its fallback budget also blocks the cycle.
func withCaps(lim config.AutopilotLimits, sq quota.State, u *model.Usage, costToday float64, now time.Time) quotaState {
	q := checkQuota(lim, u, costToday, now)
	if q.reason == protocol.ReasonQuotaUnknown && sq.Budget != nil && sq.Budget.Active {
		// no % and no autopilot budget, but ai.quota.budget_usd_per_day is a known quota
		q = quotaState{ok: true, source: "budget"}
	}
	if q.ok && sq.Blocked {
		q.ok, q.reason, q.detail, q.resetsAt = false, protocol.ReasonQuota, sq.Detail, sq.Until
	}
	return q
}

// guardReasons are recorded as skipped cycles; the others are just states.
func recordable(reason string) bool {
	return reason == protocol.ReasonQuota || reason == protocol.ReasonQuotaUnknown || reason == protocol.ReasonTaskLimit
}

// autopilotStatus evaluates whether a project is due for a cycle. It does
// not change any state.
func (s *Server) autopilotStatus(p *config.Project) (protocol.AutopilotStatus, error) {
	a := p.Autopilot
	now := time.Now()
	out := protocol.AutopilotStatus{Project: p.ID, Enabled: a.Enabled, YAMLLimits: a.Limits()}
	st, err := s.store.GetAutopilotState(p.ID)
	if err != nil {
		return out, err
	}
	out.Paused, out.PausedReason, out.RunNow, out.Usage = st.Paused, st.PausedReason, st.RunNow, st.Usage
	out.Limits, out.Sources = out.YAMLLimits.Merge(st.Overrides)
	if out.CostToday, err = s.store.ProjectCostSince(p.ID, now.Add(-24*time.Hour)); err != nil {
		return out, err
	}
	if out.Active, err = s.store.AutopilotActive(p.ID); err != nil {
		return out, err
	}
	if out.Today, err = s.store.AutopilotCreatedSince(p.ID, now.Add(-24*time.Hour)); err != nil {
		return out, err
	}
	q := withCaps(out.Limits, s.subscriptionQuota(p.SubscriptionID(), now, false), st.Usage, out.CostToday, now)
	out.UsagePct, out.QuotaSource = q.pct, q.source
	block := func(reason, detail string, next time.Time) (protocol.AutopilotStatus, error) {
		out.Reason, out.Detail = reason, detail
		if !next.IsZero() {
			out.NextAt = &next
		}
		return out, nil
	}
	if !a.Enabled {
		return block("disabled", "autopilot.enabled is false", time.Time{})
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

// guards applies the quota and task limits.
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

// limitReader is the subset of the store recheck needs; *store.Store and
// *store.CycleTx both implement it.
type limitReader interface {
	GetAutopilotState(project string) (*store.AutopilotState, error)
	ProjectCostSince(project string, t time.Time) (float64, error)
	AutopilotActive(project string) (int, error)
	AutopilotCreatedSince(project string, t time.Time) (int, error)
}

// recheck re-evaluates quota and task limits right before creating a task.
func recheck(db limitReader, p *config.Project, lim config.AutopilotLimits, sq quota.State) (string, string) {
	now := time.Now()
	st, err := db.GetAutopilotState(p.ID)
	if err != nil {
		return "error", err.Error()
	}
	cost, _ := db.ProjectCostSince(p.ID, now.Add(-24*time.Hour))
	active, _ := db.AutopilotActive(p.ID)
	today, _ := db.AutopilotCreatedSince(p.ID, now.Add(-24*time.Hour))
	reason, detail, _ := guards(lim, withCaps(lim, sq, st.Usage, cost, now), active, today)
	return reason, detail
}

// heartbeatAutopilot decides which owned projects are due and which need a
// usage probe; guard blocks are recorded as skipped cycles.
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
		if recordable(st.Reason) {
			s.store.RecordSkip(p, st.Reason, st.Detail)
		}
		if st.Reason == protocol.ReasonQuotaUnknown && st.Usage == nil && b.Project.AI.Provider == "claude-code" {
			resp.UsageProbe = append(resp.UsageProbe, p)
		}
	}
}

// ------------------------------------------------------------------ worker API

func (s *Server) hAutopilotClaim(w http.ResponseWriter, r *http.Request) {
	id, p := workerID(r), r.PathValue("project")
	b, ok := s.bundle(p)
	if !ok || !b.Project.Autopilot.Enabled || !serves(s.ownedProjects(id, s.projectsFor(id, nil)), p) {
		httpErr(w, 403, "autopilot of this project is not owned by this worker")
		return
	}
	st, err := s.autopilotStatus(&b.Project)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if !st.Due {
		if recordable(st.Reason) {
			s.store.RecordSkip(p, st.Reason, st.Detail)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	c, err := s.store.ClaimCycle(p, id, cycleLease)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if c == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.store.SetAutopilotRunNow(p, false)
	lim := st.Limits
	max := min(lim.MaxTasksPerCycle, lim.MaxActiveTasks-st.Active, lim.MaxTasksPerDay-st.Today)
	recent, _ := s.store.RecentFindings(p, time.Now().Add(-b.Project.Autopilot.DedupeWindow.D()), 100)
	s.log.Info("autopilot cycle started", "project", p, "cycle", c.ID, "worker", id, "max", max)
	writeJSON(w, protocol.AutopilotClaim{Cycle: c, Max: max, Recent: recent})
}

var nonAlnum = regexp.MustCompile(`[^a-z0-9]+`)

// normTitle lowercases, strips accents and punctuation (dedupe key).
func normTitle(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("á", "a", "à", "a", "ã", "a", "â", "a", "é", "e", "ê", "e", "í", "i",
		"ó", "o", "ô", "o", "õ", "o", "ú", "u", "ü", "u", "ç", "c").Replace(s)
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

func mergeLabels(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lists {
		for _, x := range l {
			x = strings.TrimSpace(x)
			if x != "" && !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		}
	}
	return out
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
	if res.Usage != nil {
		s.store.SetUsage(c.Project, res.Usage)
	}
	if err := s.store.AddCycleCalls(c.ID, c.Project, c.WorkerID, res.Calls); err != nil {
		s.log.Warn("autopilot usage not stored", "cycle", c.ID, "err", err)
	}
	b, ok := s.bundle(c.Project)
	if res.Error == "" && !ok {
		res.Error = "project config not loaded on the control plane"
	}
	if res.Error != "" {
		if err := s.store.FinishCycle(c.ID, c.WorkerID, protocol.CycleFailed, res.Summary, res.Error, res.Findings, res.CostUSD); errors.Is(err, store.ErrNotFound) {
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
	st, _ := s.store.GetAutopilotState(p.ID)
	lim, _ := p.Autopilot.Limits().Merge(st.Overrides)
	sq := s.subscriptionQuota(p.SubscriptionID(), time.Now(), false) // before the tx: it reads the store
	since := time.Now().Add(-p.Autopilot.DedupeWindow.D())
	labels := mergeLabels(p.Tracker.Create.Labels, p.Autopilot.Labels)
	var created, dups, blocked int
	// One transaction claims the cycle, creates the ingests/findings and
	// finishes it: a stale, concurrent or retried POST creates nothing (409),
	// and any error rolls everything back (500, safe to retry). fn must only
	// use tx — a s.store call here would deadlock on the single connection.
	err = s.store.CompleteCycle(c.ID, c.WorkerID, res.CostUSD, func(tx *store.CycleTx) (string, []protocol.AutopilotFinding, error) {
		findings := append([]protocol.AutopilotFinding(nil), res.Findings...)
		created, dups, blocked = 0, 0, 0
		var blockReason string
		for i := range findings {
			f := &findings[i]
			f.Title, f.Briefing = strings.TrimSpace(f.Title), strings.TrimSpace(f.Briefing)
			if f.Briefing == "" {
				f.Outcome = "invalid"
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
				f.Outcome = "duplicate"
				dups++
				continue
			}
			if created >= lim.MaxTasksPerCycle {
				f.Outcome = "over_limit"
				blocked++
				continue
			}
			if reason, detail := recheck(tx, p, lim, sq); reason != "" {
				f.Outcome = "blocked:" + reason
				blocked++
				blockReason = reason + " (" + detail + ")"
				continue
			}
			if f.Repo != "" {
				if _, ok := p.Repo(f.Repo); !ok {
					f.Repo = ""
				}
			}
			id, err := tx.CreateIngest(p.ID, f.Title, autopilotBriefing(f, c.ID), labels, "autopilot", f.Repo)
			if err != nil {
				return "", nil, err
			}
			if err := tx.AddFinding(p.ID, fp, f.Title, tn, id); err != nil {
				return "", nil, err
			}
			f.Outcome, f.IngestID = "created", id
			created++
		}
		summary := fmt.Sprintf("%d sugestão(ões): %d tarefa(s) criada(s), %d duplicada(s)", len(findings), created, dups)
		if blocked > 0 {
			summary += fmt.Sprintf(", %d bloqueada(s) por limite", blocked)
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

// maybeAutoPause pauses the loop after failPauseAfter failed cycles in a row.
func (s *Server) maybeAutoPause(project, lastErr string) {
	if streak, _ := s.store.FailedStreak(project, failPauseAfter); streak {
		s.log.Warn("autopilot paused after repeated failures", "project", project)
		s.store.SetAutopilotPaused(project, true, fmt.Sprintf("pausado automaticamente: %d ciclos falharam seguidos (último: %s)", failPauseAfter, truncate(lastErr, 300)))
	}
}

func autopilotBriefing(f *protocol.AutopilotFinding, cycleID string) string {
	var meta []string
	for _, kv := range [][2]string{{"categoria", f.Category}, {"prioridade", f.Priority}, {"repo", f.Repo}} {
		if strings.TrimSpace(kv[1]) != "" {
			meta = append(meta, kv[0]+": "+strings.TrimSpace(kv[1]))
		}
	}
	return f.Briefing + "\n\n---\n_🤖 Encontrado pelo autopilot (ciclo " + cycleID + ")" +
		func() string {
			if len(meta) == 0 {
				return ""
			}
			return " · " + strings.Join(meta, " · ")
		}() + "._"
}

// ------------------------------------------------------------------ admin API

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
		if st.Cycles, err = s.store.ListCycles(id, 20); err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		if st.Cycles == nil {
			st.Cycles = []*protocol.AutopilotCycle{}
		}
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
		st, _ := s.store.GetAutopilotState(p)
		if st != nil && st.Paused {
			httpErr(w, 409, "autopilot is paused: resume it first")
			return
		}
		err = s.store.SetAutopilotRunNow(p, true)
	case "pause":
		err = s.store.SetAutopilotPaused(p, true, "pausado manualmente")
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
	p := b.Project.ID
	if r.Method == http.MethodDelete {
		if err := s.store.SetAutopilotOverrides(p, config.LimitOverrides{}); err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		w.WriteHeader(204)
		return
	}
	var in config.LimitOverrides
	if err := decode(r, &in); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	st, err := s.store.GetAutopilotState(p)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	next := st.Overrides.Update(in)
	eff, _ := b.Project.Autopilot.Limits().Merge(next)
	if err := eff.Validate(); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if err := s.store.SetAutopilotOverrides(p, next); err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(204)
}
