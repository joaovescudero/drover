package server

// Live Activities: the app starts one per run it follows and registers its
// push token (POST /api/devices, kind=liveactivity). The server follows the
// change feed (every origin of a run change: worker updates, cancel, lease
// expiry, retry...) and, when the status, step or wait of a followed run
// changes, queues an APNs liveactivity push on the pusher: "update" while
// the run goes on, "end" when it finishes. Tokens near the 8 h ActivityKit
// limit get an "end" and are dropped. Push-to-start tokens are only stored.

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/push"
	"github.com/joaovescudero/drover/internal/store"
)

const (
	// laDismissAfter keeps a finished activity on the Lock Screen.
	laDismissAfter = 30 * time.Minute
	// How long APNs keeps trying to deliver.
	laUpdateTTL = time.Hour
	laEndTTL    = 8 * time.Hour
	// laMaxAge ends an activity before ActivityKit's 8 h limit (counted from
	// the token's created_at, inherited across token changes).
	laMaxAge = 7*time.Hour + 50*time.Minute
	// laExpireEvery is how often Server.loop looks for old activities.
	laExpireEvery = time.Minute
	// laChangesPage is how many changes one feed query reads.
	laChangesPage = 500
)

// laState is what a Live Activity shows of a run that triggers a push.
type laState struct{ status, step, waitingFor string }

func laStateOf(r *protocol.Run) laState {
	return laState{status: r.Status, step: r.CurrentStep, waitingFor: r.WaitingFor}
}

// liveActivities is the last state queued per run (memory only: after a
// restart the first change of a run may resend the same state, harmless).
type liveActivities struct {
	mu     sync.Mutex
	sent   map[string]laState
	cursor atomic.Int64 // change feed seq already seen (written by the watch goroutine)
}

// mark records st as sent for run and reports whether it changed.
func (l *liveActivities) mark(run string, st laState) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sent == nil {
		l.sent = map[string]laState{}
	}
	if prev, ok := l.sent[run]; ok && prev == st {
		return false
	}
	l.sent[run] = st
	return true
}

// keep forgets the runs no token follows any more.
func (l *liveActivities) keep(runs map[string]bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id := range l.sent {
		if !runs[id] {
			delete(l.sent, id)
		}
	}
}

// startLiveActivityWatch follows the change feed from its current end until
// the pusher stops. Called by startPush.
func (s *Server) startLiveActivityWatch() {
	p := s.push
	if _, max, err := s.store.ChangeBounds(); err != nil {
		s.log.Error("live activity: change bounds", "err", err)
	} else {
		p.la.cursor.Store(max)
	}
	wake, unsubscribe := s.hub.Subscribe()
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer unsubscribe()
		for {
			select {
			case <-p.ctx.Done():
				return
			case <-wake:
				s.scanLiveActivities()
			}
		}
	}()
}

// scanLiveActivities reads the run changes since the cursor and queues the
// pushes of the followed runs whose state changed.
func (s *Server) scanLiveActivities() {
	la := &s.push.la
	for {
		cs, err := s.store.Changes(la.cursor.Load(), laChangesPage)
		if err != nil {
			s.log.Error("live activity: read changes", "err", err)
			return
		}
		var ids []string
		seen := map[string]bool{}
		for _, c := range cs {
			if c.Kind == store.ChangeRun && !seen[c.RefID] {
				seen[c.RefID] = true
				ids = append(ids, c.RefID)
			}
		}
		if len(ids) > 0 {
			s.liveActivityChanges(ids)
		}
		if len(cs) > 0 {
			la.cursor.Store(cs[len(cs)-1].Seq) // after the pushes are queued
		}
		if len(cs) < laChangesPage {
			return
		}
	}
}

// liveActivityChanges queues a push for each run in ids that a Live
// Activity token of the app follows and whose state changed since the last
// push.
func (s *Server) liveActivityChanges(ids []string) {
	p := s.push
	devices, err := s.store.ListDevices(protocol.DeviceKindLiveActivity)
	if err != nil {
		s.log.Error("live activity: list tokens", "err", err)
		return
	}
	followed := map[string]bool{}
	for _, d := range devices {
		if d.BundleID == p.bundleID {
			followed[d.RunID] = true
		}
	}
	p.la.keep(followed)
	for _, id := range ids {
		if !followed[id] {
			continue
		}
		run, err := s.store.GetRun(id)
		if err != nil {
			s.log.Warn("live activity: read run", "run", id, "err", err)
			continue
		}
		if p.la.mark(id, laStateOf(run)) {
			s.enqueuePush(liveActivityJob(run, nil, time.Now()))
		}
	}
}

// liveActivityRegistered sends the current state to a token just registered
// (the activity may have started from a stale copy of the run).
func (s *Server) liveActivityRegistered(run *protocol.Run, d store.Device) {
	p := s.push
	if p == nil || d.BundleID != p.bundleID {
		return
	}
	p.la.mark(run.ID, laStateOf(run))
	s.enqueuePush(liveActivityJob(run, &d, time.Now()))
}

// liveActivityJob is the push of run's current state: end when it finished.
func liveActivityJob(run *protocol.Run, to *store.Device, now time.Time) pushJob {
	j := pushJob{kind: protocol.DeviceKindLiveActivity, event: push.LAEventUpdate, run: *run, at: now, to: to}
	if protocol.Terminal(run.Status) {
		j.event, j.dismissal = push.LAEventEnd, now.Add(laDismissAfter)
	}
	return j
}

// expireLiveActivities ends and drops the tokens close to the 8 h limit, at
// most once per laExpireEvery. No-op without push.
func (s *Server) expireLiveActivities(now time.Time) {
	p := s.push
	if p == nil || (!s.lastLAExpire.IsZero() && now.Sub(s.lastLAExpire) < laExpireEvery) {
		return
	}
	s.lastLAExpire = now
	devices, err := s.store.ListLiveActivitiesCreatedBefore(now.Add(-laMaxAge))
	if err != nil {
		s.log.Error("live activity: list old tokens", "err", err)
		s.report(errorReport{Kind: reportProcess, Op: "sweep_devices", Message: err.Error()})
		return
	}
	for _, d := range devices {
		if _, err := s.store.DeleteDevice(d.Token); err != nil {
			s.log.Error("live activity: remove old token", "token", tokenPrefix(d.Token), "err", err)
			continue
		}
		s.log.Info("live activity: ended at the 8 h limit", "token", tokenPrefix(d.Token), "run", d.RunID)
		if d.BundleID != p.bundleID {
			continue
		}
		run, err := s.store.GetRun(d.RunID)
		if err != nil {
			continue // run gone: nothing to show
		}
		j := liveActivityJob(run, &d, now)
		j.event, j.dismissal = push.LAEventEnd, now
		s.enqueuePush(j)
	}
}

// laPriority: 10 (immediate, uses the activity's budget) when the run waits
// for the person or ends; 5 otherwise.
func laPriority(j pushJob) int {
	if j.event == push.LAEventEnd || j.run.WaitingFor == "approval" || j.run.WaitingFor == "input" {
		return push.PriorityHigh
	}
	return push.PriorityLow
}

// notifyLiveActivity sends one liveactivity push to the job's token, or to
// every token of the app following the run.
func (s *Server) notifyLiveActivity(ctx context.Context, j pushJob) {
	p := s.push
	var devices []store.Device
	if j.to != nil {
		devices = []store.Device{*j.to}
	} else {
		all, err := s.store.ListDevices(protocol.DeviceKindLiveActivity)
		if err != nil {
			s.log.Error("push: list live activity tokens", "err", err)
			s.report(errorReport{Kind: reportProcess, Op: "apns", Message: "list devices: " + err.Error()})
			return
		}
		for _, d := range all {
			if d.BundleID == p.bundleID && d.RunID == j.run.ID {
				devices = append(devices, d)
			}
		}
	}
	if len(devices) == 0 {
		return
	}
	run := &j.run
	payload, err := push.LiveActivityPayload(push.LAEvent{Event: j.event, Timestamp: j.at,
		Step: run.CurrentStep, Status: run.Status, WaitingFor: run.WaitingFor, StartedAt: run.CreatedAt,
		Message: run.Message, Dismissal: j.dismissal})
	if err != nil {
		s.log.Error("push: live activity payload", "run", run.ID, "err", err)
		s.report(errorReport{Kind: reportProcess, Op: "apns", Message: "build live activity payload: " + err.Error()})
		return
	}
	ttl := laUpdateTTL
	if j.event == push.LAEventEnd {
		ttl = laEndTTL
	}
	for _, d := range devices {
		n := push.Notification{Token: d.Token, Environment: d.Environment, Expiration: j.at.Add(ttl), Payload: payload,
			PushType: push.PushTypeLiveActivity, Priority: laPriority(j)}
		s.sendPush(ctx, n, j)
		if ctx.Err() != nil {
			return
		}
	}
}
