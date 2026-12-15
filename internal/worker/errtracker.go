package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
)

// Process errors (outside any run) become error reports on the control
// plane. Config/bundle/directory errors are reported at once; network and
// polling errors only when they repeat. Reports wait in a bounded queue
// because the failures that matter most (heartbeat, lease) happen exactly
// when the server is unreachable.
//
// Network failures (DNS, dial, connection reset, timeouts; see isNetErr) of
// calls made through failErr are transient: a laptop that lost wifi or went
// to sleep fails every poll for a while and then recovers on its own. They
// are only reported once the streak has lasted netRepeatFor; repeatCount does
// not apply. Within a streak the most recent error decides the rule, so an
// HTTP 5xx in the middle of network failures can still trigger the report
// through repeatCount.
const (
	repeatCount    = 5                // consecutive failures before reporting
	repeatFor      = 10 * time.Minute // ...or failing for this long
	netRepeatFor   = 30 * time.Minute // network failures: only after this long
	errQueueMax    = 50               // queued reports kept while the server is away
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

	mu      sync.Mutex
	ops     map[string]*opState // op[:project]
	queue   []protocol.ProcessError
	dropped int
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

// fail records a failure of op. immediate reports the first occurrence;
// otherwise the failure is reported once it repeated repeatCount times in a
// row or has been failing for repeatFor. Each failure streak is reported once.
func (t *errTracker) fail(op, project, msg string, immediate bool) {
	t.record(op, project, msg, immediate, false)
}

// failErr records a failure of op caused by err, with message prefix+err.
// Network errors (isNetErr) only report after netRepeatFor of continuous
// failure; any other error follows the rules of fail.
func (t *errTracker) failErr(op, project, prefix string, err error, immediate bool) {
	t.record(op, project, prefix+err.Error(), immediate, isNetErr(err))
}

func (t *errTracker) record(op, project, msg string, immediate, transient bool) {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.ops[opKey(op, project)]
	if st == nil {
		st = &opState{first: now}
		t.ops[opKey(op, project)] = st
	}
	st.count++
	due := immediate || st.count >= repeatCount || now.Sub(st.first) >= repeatFor
	if transient && !immediate {
		due = now.Sub(st.first) >= netRepeatFor
	}
	if st.reported || !due {
		return
	}
	st.reported = true
	if t.redact != nil {
		msg = t.redact(project, msg)
	}
	t.push(protocol.ProcessError{Kind: "process", Project: project, Op: op, Message: msg, Count: st.count, FirstAt: st.first.UTC(), LastAt: now.UTC()})
}

// isNetErr reports whether err is a transport failure between the worker
// and a remote endpoint (no DNS, no route, connection refused/reset, timeout,
// connection closed mid-response) rather than an answer from the server.
func isNetErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && (opErr.Op == "dial" || opErr.Op == "read" || opErr.Op == "write") {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	// Fallback for errors that lost their type along the way.
	msg := err.Error()
	for _, s := range []string{"no such host", "connection refused", "connection reset", "i/o timeout", "network is unreachable", "Client.Timeout"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// ok resets op after a success.
func (t *errTracker) ok(op, project string) {
	t.mu.Lock()
	delete(t.ops, opKey(op, project))
	t.mu.Unlock()
}

// push appends to the queue, dropping the oldest beyond errQueueMax. Caller holds mu.
func (t *errTracker) push(items ...protocol.ProcessError) {
	t.queue = append(t.queue, items...)
	if n := len(t.queue) - errQueueMax; n > 0 {
		t.queue = append([]protocol.ProcessError(nil), t.queue[n:]...)
		t.dropped += n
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

// putBack re-queues reports that could not be sent, ahead of newer ones.
func (t *errTracker) putBack(items []protocol.ProcessError) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rest := t.queue
	t.queue = nil
	t.push(append(items, rest...)...)
}

// flush sends queued reports. Failures to send are never themselves
// reported (anti-loop); the reports stay queued for the next attempt.
func (t *errTracker) flush(ctx context.Context, api *client.Client) {
	items := t.take()
	if len(items) == 0 {
		return
	}
	if _, err := api.Do(ctx, "POST", "/api/worker/errors", items, nil); err != nil {
		if strings.Contains(err.Error(), " 404 ") {
			return // control plane without error reports support
		}
		t.putBack(items)
		return
	}
	t.log.Info("process errors reported", "n", len(items))
}
