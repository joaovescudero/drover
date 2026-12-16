package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

func (e *closeEnv) retryFailed(req any) protocol.RetryFailedResponse {
	e.t.Helper()
	code, body := e.do("admin", "POST", "/api/runs/retry-failed", req)
	if code != 200 {
		e.t.Fatalf("retry-failed: %d %s", code, body)
	}
	var out protocol.RetryFailedResponse
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		e.t.Fatal(err, body)
	}
	return out
}

func (e *closeEnv) events(id string) string {
	e.t.Helper()
	evs, err := e.s.store.Events(id, 0, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var all []string
	for _, ev := range evs {
		all = append(all, ev.Message)
	}
	return strings.Join(all, "\n")
}

func skipReasons(r protocol.RetryFailedResponse) map[string]string {
	m := map[string]string{}
	for _, s := range r.Skipped {
		m[s.ID] = s.Reason
	}
	return m
}

func TestRetryFailedIDs(t *testing.T) {
	e := newCloseEnv(t)
	open := e.run("acme", "A-1", model.StatusFailed, "")
	closed := e.run("acme", "A-2", model.StatusFailed, "")
	if code, body := e.do("admin", "POST", "/api/runs/"+closed+"/close", nil); code != 204 {
		t.Fatalf("close: %d %s", code, body)
	}
	conflict := e.run("acme", "A-3", model.StatusFailed, "")
	if _, err := e.s.store.Decide(protocol.Decision{RunID: open, Key: "gate#1", Approved: true}); err != nil {
		t.Fatal(err)
	}
	blocker, err := e.s.store.CreateRun(store.NewRun{Project: "acme", Task: model.Task{Key: "A-3", Title: "t"}, Status: model.StatusPending})
	if err != nil || blocker == nil {
		t.Fatalf("blocker: %v %v", blocker, err)
	}
	succeeded := e.run("acme", "A-5", model.StatusSucceeded, "")
	cancelled := e.run("acme", "A-6", model.StatusCancelled, "")
	running := e.run("acme", "A-7", model.StatusRunning, "")

	ids := []string{open, open, closed, conflict, succeeded, cancelled, running, "nope"}
	r := e.retryFailed(protocol.RetryFailedRequest{IDs: ids, Project: "other"})
	if len(r.Retried) != 1 || r.Retried[0] != open {
		t.Fatalf("retried = %v (skipped %+v)", r.Retried, r.Skipped)
	}
	want := map[string]string{
		closed:    "run closed",
		conflict:  "another run for the task is active",
		succeeded: "run not failed (succeeded)",
		cancelled: "run not failed (cancelled)",
		running:   "run still active",
		"nope":    "run not found",
	}
	got := skipReasons(r)
	if len(r.Skipped) != len(want) {
		t.Fatalf("skipped = %+v", r.Skipped)
	}
	for id, reason := range want {
		if got[id] != reason {
			t.Errorf("skip %s = %q, want %q", id, got[id], reason)
		}
	}

	run := e.get(open)
	if run.Status != model.StatusQueued || run.StartStep != "build" {
		t.Fatalf("retried run = %+v", run)
	}
	if c, _ := e.s.store.Control(open); len(c.Decisions) != 0 {
		t.Fatalf("decisions left: %+v", c.Decisions)
	}
	ev := e.events(open)
	for _, w := range []string{"retry from build (bulk)", "previous decisions cleared (1)"} {
		if !strings.Contains(ev, w) {
			t.Errorf("events missing %q:\n%s", w, ev)
		}
	}
	if r := e.get(conflict); r.Status != model.StatusFailed {
		t.Fatalf("conflicting run changed: %+v", r)
	}

	r = e.retryFailed(protocol.RetryFailedRequest{IDs: []string{open}})
	if len(r.Retried) != 0 || skipReasons(r)[open] != "run still active" {
		t.Fatalf("second call = %+v", r)
	}
}

func TestRetryFailedEndStep(t *testing.T) {
	e := newCloseEnv(t)
	r, err := e.s.store.CreateRun(store.NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Repo: "app", Status: model.StatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.store.Lease("w1", "", []string{"acme"}, store.RunLease, 0, nil, store.Yield{}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.UpdateRun(r.ID, "w1", protocol.RunUpdate{Status: model.StatusFailed, CurrentStep: "end", Repo: "app"}); err != nil {
		t.Fatal(err)
	}
	out := e.retryFailed(protocol.RetryFailedRequest{IDs: []string{r.ID}})
	if len(out.Retried) != 1 {
		t.Fatalf("out = %+v", out)
	}
	if run := e.get(r.ID); run.StartStep != "@start" {
		t.Fatalf("start step = %q", run.StartStep)
	}
	if ev := e.events(r.ID); !strings.Contains(ev, "retry from start (bulk)") {
		t.Fatalf("events:\n%s", ev)
	}
}

func TestRetryFailedFilters(t *testing.T) {
	e := newCloseEnv(t)
	var acme []string
	for i := 0; i < 205; i++ {
		source := ""
		if i == 0 {
			source = protocol.SourceAutopilot
		}
		r, err := e.s.store.CreateRun(store.NewRun{Project: "acme", Task: model.Task{Key: fmt.Sprintf("A-%d", i), Title: "t"}, Status: model.StatusQueued, Source: source})
		if err != nil {
			t.Fatal(err)
		}
		e.s.store.SetStatus(r.ID, anyStatus, model.StatusFailed, "boom")
		acme = append(acme, r.ID)
	}
	auto := acme[0]
	other := e.run("gh", "#1", model.StatusFailed, "")

	dry := e.retryFailed(protocol.RetryFailedRequest{Project: "acme", Source: "autopilot", DryRun: true})
	if len(dry.Retried) != 1 || dry.Retried[0] != auto || len(dry.Runs) != 1 || dry.Runs[0].ID != auto || dry.Runs[0].State != nil {
		t.Fatalf("dry run = %+v", dry)
	}
	if r := e.get(auto); r.Status != model.StatusFailed {
		t.Fatalf("dry run retried %+v", r)
	}
	out := e.retryFailed(protocol.RetryFailedRequest{Project: "acme", Source: "autopilot"})
	if len(out.Retried) != 1 || out.Retried[0] != auto {
		t.Fatalf("autopilot = %+v", out)
	}
	out = e.retryFailed(protocol.RetryFailedRequest{Project: "acme", Source: "manual"})
	if len(out.Retried) != 204 || len(out.Skipped) != 0 {
		t.Fatalf("manual: retried %d skipped %+v", len(out.Retried), out.Skipped)
	}
	if r := e.get(other); r.Status != model.StatusFailed {
		t.Fatalf("other project touched: %+v", r)
	}
	out = e.retryFailed(map[string]any{})
	if len(out.Retried) != 1 || out.Retried[0] != other {
		t.Fatalf("all = %+v", out)
	}
	if out = e.retryFailed(protocol.RetryFailedRequest{}); len(out.Retried) != 0 || len(out.Skipped) != 0 {
		t.Fatalf("nothing left = %+v", out)
	}
}

func TestRetryFailedRequestErrors(t *testing.T) {
	e := newCloseEnv(t)
	if code, _ := e.do("w1", "POST", "/api/runs/retry-failed", nil); code != 401 {
		t.Fatalf("worker token: %d", code)
	}
	if code, _ := e.do("admin", "POST", "/api/runs/retry-failed", "bad"); code != 400 {
		t.Fatalf("bad body: %d", code)
	}
	ids := make([]string, protocol.MaxRetryFailedIDs+1)
	if code, _ := e.do("admin", "POST", "/api/runs/retry-failed", protocol.RetryFailedRequest{IDs: ids}); code != 400 {
		t.Fatalf("too many ids: %d", code)
	}
	if code, body := e.do("admin", "POST", "/api/runs/retry-failed", nil); code != 200 || !strings.Contains(body, `"retried":[]`) {
		t.Fatalf("empty: %d %s", code, body)
	}
	if code, _ := e.do("admin", "GET", "/api/runs/retry-failed", nil); code != 404 {
		t.Fatalf("GET retry-failed = %d (want run lookup 404)", code)
	}
	if code, _ := e.do("admin", "POST", "/api/runs/retry-failed/retry", nil); code != 404 {
		t.Fatalf("retry of run named retry-failed = %d", code)
	}
}

func TestRetrySingleUnchanged(t *testing.T) {
	e := newCloseEnv(t)
	if code, _ := e.do("admin", "POST", "/api/runs/nope/retry", nil); code != 404 {
		t.Fatalf("missing: %d", code)
	}
	id := e.run("acme", "A-1", model.StatusFailed, "")
	if code, body := e.do("admin", "POST", "/api/runs/"+id+"/retry", nil); code != 204 {
		t.Fatalf("retry: %d %s", code, body)
	}
	if code, body := e.do("admin", "POST", "/api/runs/"+id+"/retry", nil); code != 409 || !strings.Contains(body, "run still active") {
		t.Fatalf("active: %d %s", code, body)
	}
	if ev := e.events(id); !strings.Contains(ev, "retry from build") || strings.Contains(ev, "bulk") {
		t.Fatalf("events:\n%s", ev)
	}
}
