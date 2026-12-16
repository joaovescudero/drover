package server

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/push"
	"github.com/joaovescudero/drover/internal/store"
)

type PushConfig struct {
	APNs *APNsConfig `yaml:"apns"`
}

type APNsConfig struct {
	Enabled  bool   `yaml:"enabled"`
	TeamID   string `yaml:"team_id"`
	KeyID    string `yaml:"key_id"`
	KeyFile  string `yaml:"key_file"`
	BundleID string `yaml:"bundle_id"`
}

const (
	pushQueueSize   = 256
	pushApprovalTTL = 24 * time.Hour
	pushStatusTTL   = time.Hour
)

type pushJob struct {
	kind      string // "": alert to the device tokens; protocol.DeviceKindLiveActivity
	event     string
	run       protocol.Run
	errorStep string

	at        time.Time
	dismissal time.Time
	to        *store.Device // nil: every Live Activity token of the run
}

type pusher struct {
	apns     *push.APNs
	bundleID string
	queue    chan pushJob

	la liveActivities

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	once   sync.Once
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
	return &pusher{apns: a, bundleID: c.BundleID, queue: make(chan pushJob, pushQueueSize)}, nil
}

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
				if s.opts.pushDone != nil {
					s.opts.pushDone(j)
				}
			}
		}
	}()
}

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

func (s *Server) pushAfterUpdate(id string, u protocol.RunUpdate, prevKey string) {
	if s.push == nil {
		return
	}
	var event string
	switch {
	case u.Status == model.StatusRunning && protocol.WaitsForPerson(u.WaitingFor):
		event = u.WaitingFor
	case u.Status == model.StatusFailed:
		event = push.EventFailed
	case u.Status == model.StatusSucceeded:
		event = push.EventSucceeded
	default:
		return
	}
	run, err := s.store.GetRun(id)
	if err != nil {
		s.log.Warn("push: read run", "run", id, "err", err)
		return
	}
	if protocol.WaitsForPerson(event) {
		if k := run.PendingKey(); k == "" || k == prevKey {
			return
		}
	}
	s.enqueuePush(pushJob{event: event, run: *run, errorStep: u.ErrorStep})
}

func (s *Server) pushMessage(j pushJob) push.Message {
	event, run := j.event, &j.run
	project := run.Project
	if b, ok := s.bundle(run.Project); ok && b.Project.Name != "" {
		project = b.Project.Name
	}
	title := project
	if t := cmp.Or(run.TaskKey, run.TaskTitle); t != "" {
		title += " · " + t
	}
	m := push.Message{Event: event, RunID: run.ID, Title: title, ApprovalKey: run.PendingKey()}
	switch event {
	case protocol.WaitingApproval:
		m.Body = "Waiting for approval in " + run.CurrentStep
	case protocol.WaitingInput:
		m.Body = "Waiting for answers in " + run.CurrentStep
	case push.EventFailed:
		m.Body = "Failed"
		if step := cmp.Or(j.errorStep, run.CurrentStep); step != "" {
			m.Body += " in " + step
		}
		if msg := strings.TrimSpace(run.Message); msg != "" {
			m.Body += ": " + msg
		}
	case push.EventSucceeded:
		m.Body = "Completed successfully"
		if run.PRURL != "" {
			m.Body += "\n" + run.PRURL
		}
	}
	return m
}

func (s *Server) notifyRun(ctx context.Context, j pushJob) {
	p := s.push
	devices, err := s.store.ListDevices(protocol.DeviceKindDevice, p.bundleID)
	if err != nil {
		s.log.Error("push: list devices", "err", err)
		s.report(errorReport{Kind: reportProcess, Op: "apns", Message: "list devices: " + err.Error()})
		return
	}
	var payload []byte
	for _, d := range devices {
		if payload == nil {
			if payload, err = push.Payload(s.pushMessage(j)); err != nil {
				s.log.Error("push: payload", "run", j.run.ID, "err", err)
				s.report(errorReport{Kind: reportProcess, Op: "apns", Message: "build payload: " + err.Error()})
				return
			}
		}
		ttl := pushStatusTTL
		if protocol.WaitsForPerson(j.event) {
			ttl = pushApprovalTTL
		}
		n := push.Notification{Token: d.Token, Environment: d.Environment, CollapseID: j.run.ID,
			Expiration: s.opts.now().Add(ttl), Payload: payload}
		s.sendPush(ctx, n, j)
		if ctx.Err() != nil {
			return
		}
	}
}

func (s *Server) sendPush(ctx context.Context, n push.Notification, j pushJob) {
	p := s.push
	tok := tokenPrefix(n.Token)
	var res push.Result
	var err error
	var out push.Outcome
	for attempt := 0; ; attempt++ {
		res, err = p.apns.Send(ctx, n)
		if ctx.Err() != nil {
			return
		}
		if out = push.Classify(res, err); out != push.Retry || attempt == push.MaxRetries {
			break
		}
		d := push.Backoff(attempt+1, res.RetryAfter)
		s.log.Warn("push: APNs failed; retrying", "token", tok, "status", res.Status, "reason", res.Reason, "err", err, "in", d)
		if s.opts.sleep(ctx, d) != nil {
			return
		}
	}
	rep := func(what string) {
		s.log.Error("push: "+what, "token", tok, "run", j.run.ID, "event", j.event)
		s.report(errorReport{Kind: reportProcess, Op: "apns", Message: what})
	}
	switch out {
	case push.Delivered:
		s.log.Info("push sent", "token", tok, "run", j.run.ID, "event", j.event, "apns_id", res.APNsID)
	case push.DropIfStale:
		ts := res.Timestamp
		if ts.IsZero() {
			ts = s.opts.now()
		}
		s.dropDevice(n.Token, res.Reason, func() (bool, error) { return s.store.DeleteDeviceIfStale(n.Token, ts) })
	case push.DropToken:
		s.dropDevice(n.Token, res.Reason, func() (bool, error) { return s.store.DeleteDevice(n.Token) })
	case push.Retry:
		if err != nil {
			rep(fmt.Sprintf("APNs send failed after %d attempts: %v", push.MaxRetries+1, err))
		} else {
			rep(fmt.Sprintf("APNs rejected push after %d attempts: %d %s", push.MaxRetries+1, res.Status, res.Reason))
		}
	default:
		rep(fmt.Sprintf("APNs rejected push: %d %s", res.Status, res.Reason))
	}
}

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
