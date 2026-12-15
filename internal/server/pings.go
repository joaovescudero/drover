package server

import (
	"net/http"
	"sort"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

// Subscription pings (ai.ping): a minimal prompt at chosen times opens the
// Claude subscription's 5h window, so it resets at a predictable time. The
// server picks due slots on the owner's heartbeat; the store row per
// subscription and slot keeps each slot to one ping.

const (
	// pingTolerance is how late a scheduled slot may still be pinged; after
	// it the slot is recorded as missed and never pinged.
	pingTolerance = 30 * time.Minute
	// pingNoAnswer is how long a slot handed to a worker may wait for its
	// outcome before the dashboard shows it as failed.
	pingNoAnswer = 10 * time.Minute
	slotLayout   = "2006-01-02 15:04"
)

type pingSlot struct {
	key string
	at  time.Time
}

// pingSlots returns the scheduled slots in (now-24h, now], computed in the
// configured zone. A time the clock skips (DST) has no slot that day.
func pingSlots(c *config.PingConfig, now time.Time) []pingSlot {
	return slotsBetween(c, now.Add(-24*time.Hour), now)
}

// nextPing is the first scheduled slot after now (zero: none).
func nextPing(c *config.PingConfig, now time.Time) time.Time {
	var next time.Time
	for _, s := range slotsBetween(c, now, now.Add(49*time.Hour)) {
		if s.at.After(now) && (next.IsZero() || s.at.Before(next)) {
			next = s.at
		}
	}
	return next
}

// slotsBetween lists the slots with from < at <= to.
func slotsBetween(c *config.PingConfig, from, to time.Time) []pingSlot {
	loc, err := c.Location()
	if err != nil {
		return nil
	}
	var out []pingSlot
	start := from.In(loc)
	for d := 0; ; d++ {
		y, m, day := start.Date()
		date := time.Date(y, m, day+d, 12, 0, 0, 0, loc)
		if date.Add(-13 * time.Hour).After(to) {
			break
		}
		y, m, day = date.Date()
		for _, t := range c.Times {
			h, mi, ok := config.ParseClock(t)
			if !ok {
				continue
			}
			at := time.Date(y, m, day, h, mi, 0, 0, loc)
			if at.Hour() != h || at.Minute() != mi { // skipped by a DST jump
				continue
			}
			if at.After(from) && !at.After(to) {
				out = append(out, pingSlot{at.Format(slotLayout), at})
			}
		}
	}
	return out
}

// subscriptionMembers lists the projects (with a valid config) on a
// subscription.
func (s *Server) subscriptionMembers(sub string) []string {
	var out []string
	for _, id := range s.projectIDs() {
		if b, ok := s.bundle(id); ok && b.Project.SubscriptionID() == sub {
			out = append(out, id)
		}
	}
	return out
}

// subscriptionUsage is the subscription's quota reading: the members'
// readings folded oldest to newest, so a window only an older reading
// carries (and that is still valid) is kept under the newest one.
func (s *Server) subscriptionUsage(projects []string) *model.Usage {
	var all []*model.Usage
	for _, p := range projects {
		st, err := s.store.GetAutopilotState(p)
		if err != nil || st.Usage == nil {
			continue
		}
		all = append(all, st.Usage)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].At.Before(all[j].At) })
	var acc *model.Usage
	for _, u := range all {
		acc = model.MergeUsage(acc, u, u.At)
	}
	return acc
}

// heartbeatPings adds to resp.UsagePing the owned projects whose
// subscription must be pinged now: a pending manual ping, or a scheduled
// slot within the tolerance not recorded yet. Projects on one subscription
// get a single ping; slots past the tolerance are recorded as missed.
func (s *Server) heartbeatPings(worker string, owned []string, resp *protocol.HeartbeatResponse, now time.Time) {
	done := map[string]string{} // subscription -> project pinged in this heartbeat
	for _, p := range owned {
		b, ok := s.bundle(p)
		if !ok {
			continue
		}
		proj := &b.Project
		sub := proj.SubscriptionID()
		rec := func(slot, project, result, detail string) bool {
			ok, err := s.store.ClaimPingSlot(store.PingRecord{Subscription: sub, Slot: slot, Project: project, WorkerID: worker, At: now, Result: result, Detail: detail})
			if err != nil {
				s.log.Error("ping slot", "project", p, "slot", slot, "err", err)
			}
			return ok
		}
		if manual, err := s.store.TakePingRequest(p); err == nil && manual {
			if !proj.CanPing() {
				continue
			}
			// A manual ping ignores skip_if_active; one per subscription.
			if done[sub] == "" && rec("manual "+now.UTC().Format(time.RFC3339Nano), p, protocol.PingSent, "manual") {
				done[sub] = p
				resp.UsagePing = append(resp.UsagePing, p)
				s.log.Info("subscription ping (manual)", "project", p, "subscription", sub, "worker", worker)
			}
		}
		c := proj.AI.Ping
		if c == nil || !c.Enabled || !proj.CanPing() {
			continue
		}
		var due []pingSlot
		for _, sl := range pingSlots(c, now) {
			if now.Sub(sl.at) <= pingTolerance {
				due = append(due, sl)
			} else {
				rec(sl.key, p, protocol.PingMissed, "no worker owned the project between "+
					sl.at.Format("15:04")+" and "+sl.at.Add(pingTolerance).Format("15:04"))
			}
		}
		for _, sl := range due {
			if by := done[sub]; by != "" {
				// Pinged in this heartbeat (another project or slot): the slot
				// is served by that ping and gets its outcome.
				rec(sl.key, by, protocol.PingSent, "")
				continue
			}
			if !rec(sl.key, p, protocol.PingSent, "") {
				continue
			}
			if c.SkipActive() {
				if u := s.subscriptionUsage(s.subscriptionMembers(sub)); u.FiveHourOpen(now) {
					s.store.SetPingSlot(sub, sl.key, protocol.PingSkippedActive,
						"5h window open until "+u.FiveHourResetsAt.In(sl.at.Location()).Format("15:04"), now)
					continue
				}
			}
			done[sub] = p
			resp.UsagePing = append(resp.UsagePing, p)
			s.log.Info("subscription ping (scheduled)", "project", p, "subscription", sub, "slot", sl.key, "worker", worker)
		}
	}
}

// notePings stores the ping outcomes a worker reported for its projects.
func (s *Server) notePings(worker string, mine []string, pings map[string]protocol.PingResult) {
	for _, p := range mine {
		r, ok := pings[p]
		if !ok {
			continue
		}
		b, ok := s.bundle(p)
		if !ok {
			continue
		}
		switch r.Result {
		case protocol.PingOK, protocol.PingFailed:
		default:
			r.Result, r.Detail = protocol.PingFailed, "unknown result "+r.Result
		}
		if len(r.Detail) > 500 {
			r.Detail = r.Detail[:500]
		}
		if _, err := s.store.FinishPings(b.Project.SubscriptionID(), p, r); err != nil {
			s.log.Error("ping result", "project", p, "err", err)
		}
		s.log.Info("subscription ping finished", "project", p, "worker", worker, "result", r.Result, "detail", r.Detail)
	}
}

// pingStatuses builds the dashboard ping state of every pingable project.
func (s *Server) pingStatuses(now time.Time) map[string]*protocol.PingStatus {
	out := map[string]*protocol.PingStatus{}
	members := map[string][]string{}
	for _, id := range s.projectIDs() {
		if b, ok := s.bundle(id); ok {
			sub := b.Project.SubscriptionID()
			members[sub] = append(members[sub], id)
		}
	}
	for _, id := range s.projectIDs() {
		b, ok := s.bundle(id)
		if !ok || !b.Project.CanPing() {
			continue
		}
		p := &b.Project
		c := p.AI.Ping
		st := &protocol.PingStatus{Subscription: p.SubscriptionID(), TZ: "UTC", SkipIfActive: c.SkipActive()}
		if c != nil {
			st.Enabled, st.Times = c.Enabled, c.Times
			if c.TZ != "" {
				st.TZ = c.TZ
			}
			if c.Enabled {
				st.Next = nextPing(c, now)
			}
		}
		if last, err := s.store.LastPing(st.Subscription); err == nil && last != nil {
			st.LastAt, st.LastSlot, st.LastResult, st.LastDetail = last.At, last.Slot, last.Result, last.Detail
			if last.Result == protocol.PingSent && now.Sub(last.At) > pingNoAnswer {
				st.LastResult, st.LastDetail = protocol.PingFailed, "no answer from worker "+last.WorkerID
			}
		}
		st.Pending, _ = s.store.PingRequested(id)
		if u := s.subscriptionUsage(members[st.Subscription]); u != nil && now.Sub(u.At) < 5*time.Hour {
			st.FiveHourResetsAt, st.FiveHourStatus = u.FiveHourResetsAt, u.FiveHourStatus
		}
		out[id] = st
	}
	return out
}

// pingOwner is the online worker that owns a project (the one its
// heartbeat delivers pings to); "" when none is online.
func (s *Server) pingOwner(project string) string {
	workers, _ := s.store.Workers(onlineWithin)
	for _, wk := range workers {
		if wk.Online && serves(s.projectsFor(wk.ID, wk.Projects), project) {
			return wk.ID
		}
	}
	return ""
}

// hPing queues a manual ping of a project's subscription, run by the
// project's owner on its next heartbeat (skip_if_active does not apply).
func (s *Server) hPing(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b, ok := s.bundle(id)
	if !ok {
		httpErr(w, 404, "unknown project "+id)
		return
	}
	if !b.Project.CanPing() {
		httpErr(w, 400, "ping requires a claude-code subscription login (ai.provider: claude-code, no ai.api_key)")
		return
	}
	owner := s.pingOwner(id)
	if owner == "" {
		httpErr(w, 409, "nenhum worker online para este projeto")
		return
	}
	if err := s.store.RequestPing(id, time.Now()); err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	s.log.Info("subscription ping requested", "project", id, "worker", owner)
	writeJSON(w, map[string]any{"queued": true, "worker": owner})
}
