package worker

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

// pingRunnerFake answers the ping prompt; release blocks it until closed.
type pingRunnerFake struct {
	calls   atomic.Int32
	release chan struct{}
	res     *agent.Result
	err     error
	req     agent.Request
	mu      sync.Mutex
}

func (f *pingRunnerFake) Run(ctx context.Context, req agent.Request, on func(agent.Event)) (*agent.Result, error) {
	f.calls.Add(1)
	f.mu.Lock()
	f.req = req
	f.mu.Unlock()
	if f.release != nil {
		<-f.release
	}
	if f.res != nil && f.res.Usage != nil && on != nil {
		on(agent.Event{Kind: "usage", Usage: f.res.Usage})
	}
	return f.res, f.err
}

func pingWorker(t *testing.T, f *pingRunnerFake) *Worker {
	w := &Worker{cfg: &Config{DataDir: t.TempDir()}, log: quietLog(), slots: newSlotSem(1),
		bundles: map[string]*config.Bundle{"alpha": {Project: config.Project{ID: "alpha"}}},
		cycles:  map[string]string{}, usage: map[string]*model.Usage{}, probes: map[string]time.Time{},
		pinging: map[string]bool{}, pingResults: map[string]protocol.PingResult{}}
	w.pingRunner = func(*config.Bundle) (agent.Runner, string, error) { return f, "/tmp/x", nil }
	return w
}

func waitPing(t *testing.T, w *Worker, project string) protocol.PingResult {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		r, ok := w.pingResults[project]
		w.mu.Unlock()
		if ok {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("ping did not finish")
	return protocol.PingResult{}
}

func TestSyncUsagePingsIgnoresProbeLimitAndRunsOneAtATime(t *testing.T) {
	reset := time.Now().Add(5 * time.Hour).UTC().Truncate(time.Second)
	f := &pingRunnerFake{release: make(chan struct{}), res: &agent.Result{Output: "OK",
		Usage: &model.Usage{Status: "allowed", At: time.Now(), FiveHourResetsAt: reset}}}
	w := pingWorker(t, f)
	w.probes["alpha"] = time.Now() // a recent probe does not hold back a ping
	w.syncUsagePings(t.Context(), []string{"alpha"})
	w.syncUsagePings(t.Context(), []string{"alpha"}) // still running: ignored
	for f.calls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	close(f.release)
	r := waitPing(t, w, "alpha")
	if r.Result != protocol.PingOK || r.At.IsZero() {
		t.Fatalf("result = %+v", r)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("calls = %d", n)
	}
	if f.req.Prompt != "Reply with OK." || f.req.Model != "haiku" || f.req.Timeout != 2*time.Minute || f.req.Dir != "/tmp/x" {
		t.Fatalf("request = %+v", f.req)
	}
	// the quota reading is kept for the heartbeat
	if u := w.usageSnapshot()["alpha"]; u == nil || !u.FiveHourResetsAt.Equal(reset) {
		t.Fatalf("usage = %+v", u)
	}
	got := w.takePingResults()
	if got["alpha"].Result != protocol.PingOK || len(w.takePingResults()) != 0 {
		t.Fatalf("take = %+v", got)
	}
	// a heartbeat that failed puts them back
	w.restorePingResults(got)
	if len(w.takePingResults()) != 1 {
		t.Fatal("not restored")
	}
	// done: a new ping runs again right away
	w.syncUsagePings(t.Context(), []string{"alpha"})
	waitPing(t, w, "alpha")
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("calls = %d", n)
	}
}

func TestSyncUsagePingsFailures(t *testing.T) {
	cases := map[string]*pingRunnerFake{
		"timeout":  {err: context.DeadlineExceeded},
		"login":    {res: &agent.Result{IsError: true, Output: "Invalid API key · Please run /login"}},
		"rejected": {res: &agent.Result{Output: "", Usage: &model.Usage{Status: "rejected", At: time.Now()}}},
	}
	for name, f := range cases {
		w := pingWorker(t, f)
		w.syncUsagePings(t.Context(), []string{"alpha"})
		r := waitPing(t, w, "alpha")
		if r.Result != protocol.PingFailed || r.Detail == "" {
			t.Errorf("%s: %+v", name, r)
		}
	}
	// unknown project
	w := pingWorker(t, &pingRunnerFake{})
	w.syncUsagePings(t.Context(), []string{"nope"})
	if r := waitPing(t, w, "nope"); r.Result != protocol.PingFailed {
		t.Fatalf("unknown project: %+v", r)
	}
}
