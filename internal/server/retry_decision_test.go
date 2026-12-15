package server

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
	"github.com/joaovescudero/drover/internal/worker"
)

// retryHarness is a real control plane plus one worker running a project with
// the given workflow, and one run for task ACME-1.
type retryHarness struct {
	t     *testing.T
	ctx   context.Context
	s     *Server
	admin *client.Client
	runID string
}

type retryDetail struct {
	Run             protocol.Run `json:"run"`
	ApprovalKey     string       `json:"approval_key"`
	DecisionPending *struct {
		Key string `json:"key"`
	} `json:"decision_pending"`
}

func newRetryHarness(t *testing.T, workflow string) *retryHarness {
	t.Helper()
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(proj, "project.yaml"), "id: acme\ntracker: {type: none}\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
	writeFile(t, filepath.Join(proj, "workflow.yaml"), workflow)
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("b", 20)
	t.Setenv("T_ADMIN", adminTok)
	t.Setenv("T_W1", wTok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN", Workers: map[string]string{"w1": "osenv:T_W1"}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w, err := worker.New(&worker.Config{Server: ts.URL, Token: "osenv:T_W1", Name: "w1",
		DataDir: filepath.Join(root, "w1"), Capacity: 1}, log)
	if err != nil {
		t.Fatal(err)
	}
	go w.Run(ctx)
	h := &retryHarness{t: t, ctx: ctx, s: s, admin: client.New(ts.URL, adminTok)}
	var run protocol.Run
	if _, err := h.admin.Do(ctx, "POST", "/api/runs", protocol.CreateRunRequest{Project: "acme", TaskKey: "ACME-1", Start: true}, &run); err != nil {
		t.Fatal(err)
	}
	h.runID = run.ID
	return h
}

func (h *retryHarness) waitFor(what string, cond func(d retryDetail) bool) retryDetail {
	h.t.Helper()
	var last retryDetail
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var d retryDetail
		if _, err := h.admin.Do(h.ctx, "GET", "/api/runs/"+h.runID, nil, &d); err == nil {
			last = d
			if cond(d) {
				return d
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	h.t.Fatalf("timeout waiting for %s; last: status=%s waiting=%s key=%s msg=%q",
		what, last.Run.Status, last.Run.WaitingFor, last.ApprovalKey, last.Run.Message)
	return retryDetail{}
}

func (h *retryHarness) decide(d protocol.Decision) {
	h.t.Helper()
	if _, err := h.admin.Do(h.ctx, "POST", "/api/runs/"+h.runID+"/decision", d, nil); err != nil {
		h.t.Fatal(err)
	}
}

func (h *retryHarness) retry(from string) {
	h.t.Helper()
	if _, err := h.admin.Do(h.ctx, "POST", "/api/runs/"+h.runID+"/retry", protocol.RetryRequest{FromStep: from}, nil); err != nil {
		h.t.Fatal(err)
	}
	// Right after the retry no decision (and no cancel) is left to replay.
	c, err := h.s.store.Control(h.runID)
	if err != nil || len(c.Decisions) != 0 || c.Cancelled {
		h.t.Fatalf("control after retry = %+v %v", c, err)
	}
}

func (h *retryHarness) events() string {
	h.t.Helper()
	evs, err := h.s.store.Events(h.runID, 0, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	var all []string
	for _, e := range evs {
		all = append(all, e.Message)
	}
	return strings.Join(all, "\n")
}

// waitingAt reports whether the run waits for a fresh human decision at key.
func waitingAt(kind, key string) func(d retryDetail) bool {
	return func(d retryDetail) bool {
		return d.Run.Status == protocol.StatusRunning && d.Run.WaitingFor == kind && d.ApprovalKey == key && d.DecisionPending == nil
	}
}

// TestRetryAfterRejectionAsksAgain: a rejected approval fails the run; a retry
// must wait at the gate again instead of replaying the old rejection.
func TestRetryAfterRejectionAsksAgain(t *testing.T) {
	h := newRetryHarness(t, `
steps:
  - {id: hello, type: log, with: {message: hi}}
  - {id: pre, type: approval, with: {message: "ready?"}}
  - {id: gate, type: approval, with: {message: "go?"}}
  - {id: done, type: log, with: {message: "approved: {{.Steps.gate.comment}}"}}
`)
	h.waitFor("first pre approval", waitingAt("approval", "pre#1"))
	h.decide(protocol.Decision{Approved: true, Comment: "pre ok"})
	h.waitFor("first approval", waitingAt("approval", "gate#1"))
	h.decide(protocol.Decision{Approved: false, Comment: "nope"})
	d := h.waitFor("rejection", func(d retryDetail) bool { return d.Run.Status == protocol.StatusFailed })
	if !strings.Contains(d.Run.Message, "nope") {
		t.Fatalf("failure message = %q", d.Run.Message)
	}

	// A retry that cannot requeue (another active run for the task) leaves
	// the decisions alone.
	blocker, err := h.s.store.CreateRun("acme", "ACME-1", "t", "", "", protocol.StatusPending, nil)
	if err != nil || blocker == nil {
		t.Fatalf("create blocker: %v", err)
	}
	if _, err := h.admin.Do(h.ctx, "POST", "/api/runs/"+h.runID+"/retry", protocol.RetryRequest{FromStep: "@start"}, nil); err == nil {
		t.Fatal("expected 409 while another run for the task is active")
	}
	if c, _ := h.s.store.Control(h.runID); len(c.Decisions) != 2 {
		t.Fatalf("failed retry deleted decisions: %+v", c)
	}
	if err := h.s.store.SetStatus(blocker.ID, store.AnyStatus, protocol.StatusCancelled, "", "test"); err != nil {
		t.Fatal(err)
	}

	h.retry("@start")
	// A stale tab posting the old key right after the retry must be refused
	// and store nothing: the run is queued or waiting at pre#1, never at
	// gate#1 yet, so the 409 is either "not waiting" or "stale".
	if _, err := h.admin.Do(h.ctx, "POST", "/api/runs/"+h.runID+"/decision",
		protocol.Decision{Key: "gate#1", Approved: true, Comment: "stale"}, nil); err == nil || !strings.Contains(err.Error(), ": 409 ") {
		t.Fatalf("stale decision after retry: err=%v", err)
	}
	if c, _ := h.s.store.Control(h.runID); len(c.Decisions) != 0 {
		t.Fatalf("stale decision stored: %+v", c.Decisions)
	}
	h.waitFor("pre approval after retry", waitingAt("approval", "pre#1"))
	h.decide(protocol.Decision{Key: "pre#1", Approved: true, Comment: "pre again"})
	h.waitFor("approval after retry", waitingAt("approval", "gate#1"))
	time.Sleep(500 * time.Millisecond) // give a stale decision time to be (wrongly) applied
	if d := h.waitFor("still waiting", func(retryDetail) bool { return true }); !waitingAt("approval", "gate#1")(d) {
		t.Fatalf("retried run did not keep waiting: status=%s waiting=%s msg=%q", d.Run.Status, d.Run.WaitingFor, d.Run.Message)
	}
	h.decide(protocol.Decision{Key: "gate#1", Approved: true, Comment: "ok now"})
	h.waitFor("success", func(d retryDetail) bool { return d.Run.Status == protocol.StatusSucceeded })

	ev := h.events()
	if strings.Contains(ev, "stale") {
		t.Errorf("stale decision logged:\n%s", ev)
	}
	for _, want := range []string{"gate#1 rejected: nope", "retry from @start", "previous decisions cleared (2)", "gate#1 approved: ok now", "approved: ok now"} {
		if !strings.Contains(ev, want) {
			t.Errorf("events missing %q:\n%s", want, ev)
		}
	}
}

// TestRetryAfterApprovalAndLaterFailureAsksAgain: an approved gate followed by
// a failing step; retrying from the start must stop at the gate again instead
// of reusing the old approval.
func TestRetryAfterApprovalAndLaterFailureAsksAgain(t *testing.T) {
	// boom only runs when the gate comment is "first" and always fails
	// (shell with no workspace), so the first attempt fails after the gate.
	h := newRetryHarness(t, `
steps:
  - {id: hello, type: log, with: {message: hi}}
  - {id: gate, type: approval, with: {message: "go?"}}
  - {id: boom, type: shell, when: '{{eq .Steps.gate.comment "first"}}', with: {run: "true"}}
  - {id: done, type: log, with: {message: "done"}}
`)
	h.waitFor("first approval", waitingAt("approval", "gate#1"))
	h.decide(protocol.Decision{Approved: true, Comment: "first"})
	d := h.waitFor("later failure", func(d retryDetail) bool { return d.Run.Status == protocol.StatusFailed })
	if d.Run.CurrentStep != "boom" {
		t.Fatalf("failed at %q: %q", d.Run.CurrentStep, d.Run.Message)
	}

	h.retry("@start")
	h.waitFor("approval after retry", waitingAt("approval", "gate#1"))
	time.Sleep(500 * time.Millisecond)
	if d := h.waitFor("still waiting", func(retryDetail) bool { return true }); !waitingAt("approval", "gate#1")(d) {
		t.Fatalf("retried run passed the gate on its own: status=%s step=%s waiting=%s",
			d.Run.Status, d.Run.CurrentStep, d.Run.WaitingFor)
	}
	h.decide(protocol.Decision{Approved: true, Comment: "second"})
	h.waitFor("success", func(d retryDetail) bool { return d.Run.Status == protocol.StatusSucceeded })
	if ev := h.events(); !strings.Contains(ev, "previous decisions cleared (1)") {
		t.Errorf("events missing cleared notice:\n%s", ev)
	}
}

// TestRetryAfterAskRejectionAsksAgain: the same applies to ask steps.
func TestRetryAfterAskRejectionAsksAgain(t *testing.T) {
	h := newRetryHarness(t, `
steps:
  - {id: ask, type: ask, with: {questions: ["Which pages?"]}}
  - {id: done, type: log, with: {message: "pages: {{index .Steps.ask.answers 0}}"}}
`)
	h.waitFor("questions", waitingAt("input", "ask#1"))
	h.decide(protocol.Decision{Approved: false, Comment: "out of scope"})
	h.waitFor("rejection", func(d retryDetail) bool { return d.Run.Status == protocol.StatusFailed })

	h.retry("")
	h.waitFor("questions after retry", waitingAt("input", "ask#1"))
	time.Sleep(500 * time.Millisecond)
	if d := h.waitFor("still waiting", func(retryDetail) bool { return true }); !waitingAt("input", "ask#1")(d) {
		t.Fatalf("retried ask did not wait: status=%s waiting=%s msg=%q", d.Run.Status, d.Run.WaitingFor, d.Run.Message)
	}
	h.decide(protocol.Decision{Approved: true, Answers: []string{"home"}})
	h.waitFor("success", func(d retryDetail) bool { return d.Run.Status == protocol.StatusSucceeded })
	if ev := h.events(); !strings.Contains(ev, "pages: home") {
		t.Errorf("events missing answer:\n%s", ev)
	}
}
