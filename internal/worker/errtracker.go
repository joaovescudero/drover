package worker

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/httpapi"
	"github.com/joaovescudero/drover/internal/protocol"
)

const (
	repeatCount    = 5
	repeatFor      = 10 * time.Minute
	netRepeatFor   = 30 * time.Minute
	errQueueMax    = 50
	errFlushPeriod = 30 * time.Second
)

type opState struct {
	count    int
	first    time.Time
	reported bool
}

type errTracker struct {
	log    *slog.Logger
	now    func() time.Time
	redact func(project, msg string) string

	mu    sync.Mutex
	ops   map[string]*opState
	queue []protocol.ProcessError
}

func newErrTracker(log *slog.Logger, redact func(project, msg string) string) *errTracker {
	return &errTracker{log: log, now: time.Now, redact: redact, ops: map[string]*opState{}}
}

func opKey(op, project string) string {
	if project == "" {
		return op
	}
	return op + ":" + project
}

func (t *errTracker) fail(op, project, msg string) {
	t.record(op, project, msg, func(*opState, time.Time) bool { return true })
}

func (t *errTracker) failErr(op, project, prefix string, err error) {
	network := httpapi.IsNetwork(err)
	t.record(op, project, prefix+err.Error(), func(st *opState, now time.Time) bool {
		if network {
			return now.Sub(st.first) >= netRepeatFor
		}
		return st.count >= repeatCount || now.Sub(st.first) >= repeatFor
	})
}

func (t *errTracker) record(op, project, msg string, due func(*opState, time.Time) bool) {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.ops[opKey(op, project)]
	if st == nil {
		st = &opState{first: now}
		t.ops[opKey(op, project)] = st
	}
	st.count++
	if st.reported || !due(st, now) {
		return
	}
	st.reported = true
	if t.redact != nil {
		msg = t.redact(project, msg)
	}
	t.push(protocol.ProcessError{Kind: protocol.ProcessErrorProcess, Project: project, Op: op, Message: msg, Count: st.count, FirstAt: st.first.UTC(), LastAt: now.UTC()})
}

func (t *errTracker) event(pe protocol.ProcessError) {
	now := t.now().UTC()
	if t.redact != nil {
		pe.Message = t.redact(pe.Project, pe.Message)
	}
	pe.Count, pe.FirstAt, pe.LastAt = 1, now, now
	t.mu.Lock()
	defer t.mu.Unlock()
	t.push(pe)
}

func (t *errTracker) ok(op, project string) {
	t.mu.Lock()
	delete(t.ops, opKey(op, project))
	t.mu.Unlock()
}

func (t *errTracker) push(items ...protocol.ProcessError) {
	t.queue = append(t.queue, items...)
	if n := len(t.queue) - errQueueMax; n > 0 {
		t.queue = append([]protocol.ProcessError(nil), t.queue[n:]...)
		t.log.Warn("error report queue full; dropped oldest reports", "dropped", n)
	}
}

func (t *errTracker) take() []protocol.ProcessError {
	t.mu.Lock()
	defer t.mu.Unlock()
	q := t.queue
	t.queue = nil
	return q
}

func (t *errTracker) putBack(items []protocol.ProcessError) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rest := t.queue
	t.queue = nil
	t.push(append(items, rest...)...)
}

func (t *errTracker) flush(ctx context.Context, api *client.Client) {
	items := t.take()
	if len(items) == 0 {
		return
	}
	if _, err := api.Do(ctx, "POST", "/api/worker/errors", items, nil); err != nil {
		t.putBack(items)
		return
	}
	t.log.Info("process errors reported", "n", len(items))
}
