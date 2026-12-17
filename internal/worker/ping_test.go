package worker

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

type pingRunnerFake struct {
	calls   atomic.Int32
	release chan struct{}
	started chan struct{}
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
	if f.started != nil {
		f.started <- struct{}{}
	}
	if f.release != nil {
		<-f.release
	}
	if f.res != nil && f.res.Usage != nil && on != nil {
		on(agent.Event{Kind: "usage", Usage: f.res.Usage})
	}
	return f.res, f.err
}

func pingWorker(t *testing.T, f *pingRunnerFake) *Worker {
	w := newWorker(&Config{DataDir: t.TempDir(), AgentSlots: 1}, nil, quietLog())
	w.bundles["alpha"] = &config.Bundle{Project: config.Project{ID: "alpha", AI: config.AIConfig{Provider: config.ProviderClaudeCode}}}
	w.QuickAgent = func(*config.Bundle) (agent.Runner, string, error) { return f, "/tmp/x", nil }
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
	f := &pingRunnerFake{release: make(chan struct{}), started: make(chan struct{}, 2), res: &agent.Result{Output: "OK",
		Usage: &model.Usage{Status: "allowed", At: time.Now(), FiveHourResetsAt: reset}}}
	w := pingWorker(t, f)
	w.probes["alpha"] = time.Now()
	w.syncUsagePings(t.Context(), []string{"alpha"})
	w.syncUsagePings(t.Context(), []string{"alpha"})
	select {
	case <-f.started:
	case <-time.After(5 * time.Second):
		t.Fatal("ping never started")
	}
	close(f.release)
	r := waitPing(t, w, "alpha")
	if r.Result != protocol.PingOK || r.At.IsZero() {
		t.Fatalf("result = %+v", r)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("calls = %d", n)
	}
	if f.req.Model != "haiku" || f.req.Timeout == 0 || f.req.Dir != "/tmp/x" {
		t.Fatalf("request = %+v", f.req)
	}
	if u := w.usageSnapshot()["alpha"]; u == nil || !u.FiveHourResetsAt.Equal(reset) {
		t.Fatalf("usage = %+v", u)
	}
	got := w.takePingResults()
	if got["alpha"].Result != protocol.PingOK || len(w.takePingResults()) != 0 {
		t.Fatalf("take = %+v", got)
	}
	w.restorePingResults(got)
	if len(w.takePingResults()) != 1 {
		t.Fatal("not restored")
	}
	w.syncUsagePings(t.Context(), []string{"alpha"})
	waitPing(t, w, "alpha")
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("calls = %d", n)
	}
}

func TestSyncUsagePingsFailures(t *testing.T) {
	cases := map[string]*pingRunnerFake{
		"timeout":  {err: context.DeadlineExceeded},
		"login":    {res: &agent.Result{IsError: true, Output: "Invalid API key · Please run /login"}, err: errors.New("agent reported error: Invalid API key · Please run /login")},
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
	w := pingWorker(t, &pingRunnerFake{})
	w.syncUsagePings(t.Context(), []string{"nope"})
	if r := waitPing(t, w, "nope"); r.Result != protocol.PingFailed {
		t.Fatalf("unknown project: %+v", r)
	}
}
