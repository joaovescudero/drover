package server

// Push: alert notifications to the iOS/macOS apps (device tokens of
// POST /api/devices) when a run waits for a person, fails or succeeds, and
// Live Activity updates (liveactivity.go). The handler only enqueues; a
// worker goroutine lists the devices, talks to APNs and handles its answers
// (token cleanup, retries, error reports).

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/push"
	"github.com/joaovescudero/drover/internal/store"
)

// PushConfig is server.yaml `push`.
type PushConfig struct {
	APNs *APNsConfig `yaml:"apns"`
}

// APNsConfig is server.yaml `push.apns`.
type APNsConfig struct {
	Enabled  bool   `yaml:"enabled"`
	TeamID   string `yaml:"team_id"`
	KeyID    string `yaml:"key_id"`
	KeyFile  string `yaml:"key_file"` // .p8; relative to server.yaml, accepts ~/
	BundleID string `yaml:"bundle_id"`
}

const (
	pushQueueSize = 256
	// pushRetries is how many times a 429/5xx/network failure is retried
	// (after 1s, 2s, 4s plus jitter, or Retry-After).
	pushRetries       = 3
	pushBackoffBase   = time.Second
	maxPushRetryAfter = time.Minute
	// How long APNs keeps trying to deliver.
	pushApprovalTTL = 24 * time.Hour
	pushStatusTTL   = time.Hour
)

// pushJob is one run event to notify.
type pushJob struct {
	kind      string // "": alert to the device tokens; protocol.DeviceKindLiveActivity
	event     string // alert: push.Event*; liveactivity: push.LAEvent*
	run       protocol.Run
	errorStep string // failed: the step that failed (RunUpdate.ErrorStep)

	// liveactivity only
	at        time.Time     // when the state was read (aps.timestamp)
	dismissal time.Time     // end: when the activity leaves the Lock Screen
	to        *store.Device // nil: every Live Activity token of the run
}

// pusher owns the queue and the goroutine that sends.
type pusher struct {
	sender   push.Sender
	bundleID string
	queue    chan pushJob

	la liveActivities // last state sent per run

	// backoff gives the wait before retry n (1-based); retryAfter is APNs'
	// Retry-After (0 = none). Tests replace both.
	backoff func(n int, retryAfter time.Duration) time.Duration
	sleep   func(ctx context.Context, d time.Duration) error

	done func(pushJob) // tests: called after each job

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
}

func defaultPushBackoff(n int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return min(retryAfter, maxPushRetryAfter)
	}
	d := pushBackoffBase << (n - 1)
	return d/2 + rand.N(d) // jitter: [d/2, 3d/2)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// setupPush validates push.apns and loads its key. Disabled or absent: nil,
// nil. It does not connect (the first send does) nor start the sender.
func setupPush(cfg *Config) (*pusher, error) {
	if cfg.Push == nil || cfg.Push.APNs == nil || !cfg.Push.APNs.Enabled {
		return nil, nil
	}
	c := cfg.Push.APNs
	var missing []string
	for _, f := range []struct{ name, v string }{
		{"team_id", c.TeamID}, {"key_id", c.KeyID}, {"key_file", c.KeyFile}, {"bundle_id", c.BundleID},
	} {
		if strings.TrimSpace(f.v) == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("push.apns: %s required when enabled", strings.Join(missing, ", "))
	}
	key, err := push.LoadKey(c.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("push.apns.key_file: %w", err)
	}
	a, err := push.NewAPNs(push.Config{TeamID: c.TeamID, KeyID: c.KeyID, BundleID: c.BundleID, Key: key})
	if err != nil {
		return nil, fmt.Errorf("push.apns: %w", err)
	}
	return &pusher{sender: a, bundleID: c.BundleID, queue: make(chan pushJob, pushQueueSize),
		backoff: defaultPushBackoff, sleep: sleepCtx}, nil
}

// startPush starts the sender goroutine (no-op when push is off).
func (s *Server) startPush() {
	p := s.push
	if p == nil {
		return
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	s.startLiveActivityWatch()
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			select {
			case <-p.ctx.Done():
				return
			case j := <-p.queue:
				if j.kind == protocol.DeviceKindLiveActivity {
					s.notifyLiveActivity(p.ctx, j)
				} else {
					s.notifyRun(p.ctx, j)
				}
				if p.done != nil {
					p.done(j)
				}
			}
		}
	}()
}

// stopPush stops the sender and waits for it (pushes in flight or queued
// are dropped). Safe to call more than once.
func (s *Server) stopPush() {
	p := s.push
	if p == nil || p.cancel == nil {
		return
	}
	p.once.Do(func() {
		p.cancel()
		p.wg.Wait()
	})
}

// enqueuePush queues a notification without blocking; a full queue drops it.
func (s *Server) enqueuePush(j pushJob) {
	if s.push == nil {
		return
	}
	select {
	case s.push.queue <- j:
	default:
		s.log.Warn("push queue full; notification dropped", "run", j.run.ID, "event", j.event)
	}
}

// pushAfterUpdate decides, after an accepted run update, whether it notifies.
// prevKey is approvalKey of the run before the update: a run that keeps
// reporting the same wait does not notify again.
func (s *Server) pushAfterUpdate(id string, u protocol.RunUpdate, prevKey string) {
	if s.push == nil {
		return
	}
	var event string
	switch {
	case u.Status == protocol.StatusRunning && (u.WaitingFor == "approval" || u.WaitingFor == "input"):
		event = push.EventApproval
		if u.WaitingFor == "input" {
			event = push.EventInput
		}
	case u.Status == protocol.StatusFailed:
		event = push.EventFailed
	case u.Status == protocol.StatusSucceeded:
		event = push.EventSucceeded
	default:
		return
	}
	run, err := s.store.GetRun(id)
	if err != nil {
		s.log.Warn("push: read run", "run", id, "err", err)
		return
	}
	if push.WaitsForPerson(event) {
		if k := approvalKey(run); k == "" || k == prevKey {
			return
		}
	}
	s.enqueuePush(pushJob{event: event, run: *run, errorStep: u.ErrorStep})
}

// pushMessage is the text of a run notification (pt-BR).
func (s *Server) pushMessage(j pushJob) push.Message {
	event, run := j.event, &j.run
	project := run.Project
	if b, ok := s.bundle(run.Project); ok && b.Project.Name != "" {
		project = b.Project.Name
	}
	title := project
	if t := firstNonEmpty(run.TaskKey, run.TaskTitle); t != "" {
		title += " · " + t
	}
	m := push.Message{Event: event, RunID: run.ID, Title: title}
	switch event {
	case push.EventApproval:
		m.Body = "Aguardando aprovação em " + run.CurrentStep
		m.ApprovalKey = approvalKey(run)
	case push.EventInput:
		m.Body = "Aguardando respostas em " + run.CurrentStep
		m.ApprovalKey = approvalKey(run)
	case push.EventFailed:
		m.Body = "Falhou"
		if step := firstNonEmpty(j.errorStep, run.CurrentStep); step != "" {
			m.Body += " em " + step
		}
		if msg := strings.TrimSpace(run.Message); msg != "" {
			m.Body += ": " + msg
		}
	case push.EventSucceeded:
		m.Body = "Concluída com sucesso"
		if run.PRURL != "" {
			m.Body += "\n" + run.PRURL
		}
	}
	return m
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// notifyRun sends one run event to every device token of the app.
func (s *Server) notifyRun(ctx context.Context, j pushJob) {
	p := s.push
	devices, err := s.store.ListDevices(protocol.DeviceKindDevice)
	if err != nil {
		s.log.Error("push: list devices", "err", err)
		s.report(errorReport{Kind: reportProcess, Op: "apns", Message: "list devices: " + err.Error()})
		return
	}
	var payload []byte
	for _, d := range devices {
		if d.BundleID != p.bundleID {
			continue
		}
		if payload == nil {
			if payload, err = push.Payload(s.pushMessage(j)); err != nil {
				s.log.Error("push: payload", "run", j.run.ID, "err", err)
				s.report(errorReport{Kind: reportProcess, Op: "apns", Message: "build payload: " + err.Error()})
				return
			}
		}
		ttl := pushStatusTTL
		if push.WaitsForPerson(j.event) {
			ttl = pushApprovalTTL
		}
		n := push.Notification{Token: d.Token, Environment: d.Environment, CollapseID: j.run.ID,
			Expiration: time.Now().Add(ttl), Payload: payload}
		s.sendPush(ctx, n, j)
		if ctx.Err() != nil {
			return
		}
	}
}

// sendPush sends to one token, retrying 429/5xx/network failures, and acts
// on the answer.
func (s *Server) sendPush(ctx context.Context, n push.Notification, j pushJob) {
	p := s.push
	tok := tokenPrefix(n.Token)
	var res push.Result
	var err error
	for attempt := 0; ; attempt++ {
		res, err = p.sender.Send(ctx, n)
		if ctx.Err() != nil {
			return // shutting down
		}
		retryable := err != nil || res.Status == http.StatusTooManyRequests || res.Status >= 500
		if !retryable || attempt == pushRetries {
			break
		}
		d := p.backoff(attempt+1, res.RetryAfter)
		s.log.Warn("push: APNs failed; retrying", "token", tok, "status", res.Status, "reason", res.Reason, "err", err, "in", d)
		if p.sleep(ctx, d) != nil {
			return
		}
	}
	rep := func(what string) {
		s.log.Error("push: "+what, "token", tok, "run", j.run.ID, "event", j.event)
		// Server-wide (config or APNs) problem: no run/project, so it dedups.
		s.report(errorReport{Kind: reportProcess, Op: "apns", Message: what})
	}
	switch {
	case err != nil:
		rep(fmt.Sprintf("APNs send failed after %d attempts: %v", pushRetries+1, err))
	case res.Status == http.StatusOK:
		s.log.Info("push sent", "token", tok, "run", j.run.ID, "event", j.event, "apns_id", res.APNsID)
	case res.Status == http.StatusGone && (res.Reason == push.ReasonUnregistered || res.Reason == push.ReasonExpiredToken):
		ts := res.Timestamp
		if ts.IsZero() {
			ts = time.Now()
		}
		s.dropDevice(n.Token, res.Reason, func() (bool, error) { return s.store.DeleteDeviceIfStale(n.Token, ts) })
	case res.Status == http.StatusBadRequest && (res.Reason == push.ReasonBadDeviceToken || res.Reason == push.ReasonDeviceTokenNotForTopic):
		s.dropDevice(n.Token, res.Reason, func() (bool, error) { return s.store.DeleteDevice(n.Token) })
	case res.Status == http.StatusTooManyRequests || res.Status >= 500:
		rep(fmt.Sprintf("APNs rejected push after %d attempts: %d %s", pushRetries+1, res.Status, res.Reason))
	default:
		rep(fmt.Sprintf("APNs rejected push: %d %s", res.Status, res.Reason))
	}
}

// dropDevice removes a token APNs no longer accepts (logged, not reported).
func (s *Server) dropDevice(token, reason string, del func() (bool, error)) {
	ok, err := del()
	switch {
	case err != nil:
		s.log.Error("push: remove device token", "token", tokenPrefix(token), "err", err)
		s.report(errorReport{Kind: reportProcess, Op: "apns", Message: "remove device token: " + err.Error()})
	case ok:
		s.log.Info("push: removed device token rejected by APNs", "token", tokenPrefix(token), "reason", reason)
	default:
		s.log.Info("push: device token re-registered after APNs rejected it; kept", "token", tokenPrefix(token), "reason", reason)
	}
}
