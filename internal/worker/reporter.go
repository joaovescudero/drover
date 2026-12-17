package worker

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

const maxPendingEvents = 5000

type reporter struct {
	api     *client.Client
	runID   string
	log     *slog.Logger
	backoff time.Duration

	mu      sync.Mutex
	pending []protocol.Event
	last    protocol.RunUpdate
	done    chan struct{}
	wg      sync.WaitGroup
	redact  func(string) string
}

func newReporter(api *client.Client, runID string, redact func(string) string, log *slog.Logger, backoff time.Duration) *reporter {
	r := &reporter{api: api, runID: runID, redact: redact, log: log, backoff: backoff, done: make(chan struct{})}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-r.done:
				r.flush()
				return
			case <-t.C:
				r.flush()
			}
		}
	}()
	return r
}

func (r *reporter) setRedact(f func(string) string) {
	r.mu.Lock()
	r.redact = f
	r.mu.Unlock()
}

func (r *reporter) mask(s string) string {
	r.mu.Lock()
	f := r.redact
	r.mu.Unlock()
	return f(s)
}

func (r *reporter) parked() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last.WaitingFor != ""
}

func (r *reporter) path(what string) string {
	return client.Pathf("/api/worker/runs/%s/%s", r.runID, what)
}

func (r *reporter) Event(step, kind, msg string) {
	if kind == protocol.EventError || kind == protocol.EventWarn {
		msg = r.mask(msg)
	}
	r.mu.Lock()
	r.pending = append(r.pending, protocol.Event{TS: time.Now().UTC(), Step: step, Kind: kind, Message: msg})
	r.mu.Unlock()
}

func (r *reporter) flush() {
	r.mu.Lock()
	evs := r.pending
	r.pending = nil
	r.mu.Unlock()
	if len(evs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := r.api.Do(ctx, "POST", r.path("events"), evs, nil); err != nil {
		r.mu.Lock()
		keep := len(r.pending) < maxPendingEvents
		if keep {
			r.pending = append(evs, r.pending...)
		}
		r.mu.Unlock()
		if !keep {
			r.log.Warn("run events dropped: the control plane is unreachable and too many are pending", "run", r.runID, "dropped", len(evs), "err", err)
		}
	}
}

func (r *reporter) Update(u protocol.RunUpdate) error {
	r.mu.Lock()
	r.last = u
	r.mu.Unlock()
	if model.Terminal(u.Status) {
		return nil
	}
	return r.send(u)
}

func (r *reporter) SlotWait(on bool) {
	r.mu.Lock()
	u := r.last
	r.mu.Unlock()
	if u.Status == "" || model.Terminal(u.Status) || u.WaitingFor != "" {
		return
	}
	if on {
		u.WaitingFor = protocol.WaitingSlot
		u.Message = slotWaitMessage
	}
	if err := r.send(u); err != nil {
		r.log.Warn("agent slot wait update failed", "run", r.runID, "err", err)
	}
}

func (r *reporter) send(u protocol.RunUpdate) error {
	u.Message = r.mask(u.Message)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := r.api.Do(ctx, "POST", r.path("update"), u, nil)
	return err
}

func (r *reporter) ProposeQueue(ctx context.Context, snap protocol.QueueSnapshot) (string, error) {
	var out protocol.IDResponse
	_, err := r.api.Do(ctx, "POST", r.path("queue"), snap, &out)
	return out.ID, err
}

func (r *reporter) Control(ctx context.Context) (protocol.Control, error) {
	var c protocol.Control
	_, err := r.api.Do(ctx, "GET", r.path("control"), nil, &c)
	return c, err
}

func (r *reporter) finalize(status, msg string, fi failureInfo) {
	r.flush()
	r.mu.Lock()
	u := r.last
	r.mu.Unlock()
	u.Status, u.Message, u.WaitingFor = status, r.mask(msg), ""
	u.FailureKind, u.ErrorStep, u.ErrorStepType = fi.kind, fi.step, fi.stepType
	err := deliver(context.Background(), r.api, r.log, r.path("update"), u, finalizeAttempts, r.backoff)
	switch {
	case err == nil:
	case client.IsConflict(err):
		r.log.Warn("final run update: run no longer leased by this worker", "run", r.runID, "status", status, "err", err)
	default:
		r.log.Error("final run update failed", "run", r.runID, "status", status, "err", err)
	}
}

func (r *reporter) Close() {
	close(r.done)
	r.wg.Wait()
}
