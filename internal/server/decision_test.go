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
)

// TestGetRunDecisionPending: once a decision is recorded for the key the run
// is waiting on, GET /api/runs/{id} stops exposing approval_key and reports
// decision_pending until the worker clears waiting_for.
func TestGetRunDecisionPending(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(proj, "project.yaml"), "id: acme\ntracker: {type: none}\n")
	writeFile(t, filepath.Join(proj, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("b", 20)
	t.Setenv("T_ADMIN", adminTok)
	t.Setenv("T_W1", wTok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN", Workers: map[string]string{"w1": "osenv:T_W1"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx := context.Background()

	run, err := s.store.CreateRun("acme", "ACME-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil || run == nil {
		t.Fatalf("create run: %v", err)
	}
	if l, err := s.store.Lease("w1", "", []string{"acme"}, time.Minute, time.Minute, nil); err != nil || l == nil || l.ID != run.ID {
		t.Fatalf("lease: %v %v", l, err)
	}
	update := func(waiting string) {
		t.Helper()
		if err := s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "refine",
			WaitingFor: waiting, State: []byte(`{"visits":{"refine":1},"ask":{"key":"ask#1","message":"?","questions":["q1"]}}`)}); err != nil {
			t.Fatal(err)
		}
	}
	type detail struct {
		ApprovalKey     string `json:"approval_key"`
		DecisionPending *struct {
			Key      string `json:"key"`
			Approved bool   `json:"approved"`
		} `json:"decision_pending"`
	}
	admin := client.New(ts.URL, adminTok)
	get := func() detail {
		t.Helper()
		var d detail
		if _, err := admin.Do(ctx, "GET", "/api/runs/"+run.ID, nil, &d); err != nil {
			t.Fatal(err)
		}
		return d
	}

	update("input")
	if d := get(); d.ApprovalKey != "ask#1" || d.DecisionPending != nil {
		t.Fatalf("before decision: %+v", d)
	}
	if _, err := admin.Do(ctx, "POST", "/api/runs/"+run.ID+"/decision",
		protocol.Decision{Key: "ask#1", Approved: true, Answers: []string{"a1"}}, nil); err != nil {
		t.Fatal(err)
	}
	if d := get(); d.ApprovalKey != "" || d.DecisionPending == nil || d.DecisionPending.Key != "ask#1" || !d.DecisionPending.Approved {
		t.Fatalf("after decision: %+v", d)
	}
	update("") // worker consumed the decision
	if d := get(); d.ApprovalKey != "" || d.DecisionPending != nil {
		t.Fatalf("after worker resumed: %+v", d)
	}
}

// TestDecisionValidation: POST /decision only accepts a decision for the key
// the run is waiting on right now, and only once per key.
func TestDecisionValidation(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(proj, "project.yaml"), "id: acme\ntracker: {type: none}\n")
	writeFile(t, filepath.Join(proj, "workflow.yaml"), "steps:\n  - {id: gate, type: approval}\n")
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("b", 20)
	t.Setenv("T_ADMIN", adminTok)
	t.Setenv("T_W1", wTok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN", Workers: map[string]string{"w1": "osenv:T_W1"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx := context.Background()
	admin := client.New(ts.URL, adminTok)

	post := func(runID string, d protocol.Decision) error {
		t.Helper()
		_, err := admin.Do(ctx, "POST", "/api/runs/"+runID+"/decision", d, nil)
		return err
	}
	expect409 := func(runID string, d protocol.Decision, msg string) {
		t.Helper()
		err := post(runID, d)
		if err == nil || !strings.Contains(err.Error(), ": 409 ") || !strings.Contains(err.Error(), msg) {
			t.Fatalf("decision %+v: want 409 %q, got %v", d, msg, err)
		}
	}
	decisions := func(runID string) map[string]protocol.Decision {
		t.Helper()
		c, err := s.store.Control(runID)
		if err != nil {
			t.Fatal(err)
		}
		return c.Decisions
	}
	expectNotWaiting := func(runID, label string) {
		t.Helper()
		for _, k := range []string{"x#1", ""} {
			expect409(runID, protocol.Decision{Key: k, Approved: true}, "run is not waiting for approval or answers")
		}
		if d := decisions(runID); len(d) != 0 {
			t.Fatalf("%s: decisions stored: %+v", label, d)
		}
	}
	update := func(runID, step, waiting, state string) {
		t.Helper()
		if err := s.store.UpdateRun(runID, "w1", protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: step,
			WaitingFor: waiting, State: []byte(state)}); err != nil {
			t.Fatal(err)
		}
	}

	run, err := s.store.CreateRun("acme", "ACME-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil || run == nil {
		t.Fatalf("create run: %v", err)
	}
	expectNotWaiting(run.ID, "queued")

	if l, err := s.store.Lease("w1", "", []string{"acme"}, time.Minute, time.Minute, nil); err != nil || l == nil || l.ID != run.ID {
		t.Fatalf("lease: %v %v", l, err)
	}
	update(run.ID, "gate", "", `{"visits":{"gate":1}}`)
	expectNotWaiting(run.ID, "running, not waiting")

	// Waiting at gate#1: another key is stale.
	update(run.ID, "gate", "approval", `{"visits":{"gate":1}}`)
	expect409(run.ID, protocol.Decision{Key: "gate#2", Approved: true}, `decision key "gate#2" is stale; run is waiting for "gate#1"`)
	if d := decisions(run.ID); len(d) != 0 {
		t.Fatalf("stale decision stored: %+v", d)
	}

	// The matching key is accepted once; a second decision cannot flip it.
	if err := post(run.ID, protocol.Decision{Key: "gate#1", Approved: true, Comment: "yes"}); err != nil {
		t.Fatal(err)
	}
	for _, again := range []bool{false, true} {
		expect409(run.ID, protocol.Decision{Key: "gate#1", Approved: again, Comment: "again"}, `a decision was already recorded for "gate#1"`)
		expect409(run.ID, protocol.Decision{Approved: again, Comment: "again"}, `a decision was already recorded for "gate#1"`)
	}
	if d := decisions(run.ID); len(d) != 1 || !d["gate#1"].Approved || d["gate#1"].Comment != "yes" {
		t.Fatalf("decisions after repeat: %+v", d)
	}

	// Input waits use the ask key: no key and the matching key both work.
	update(run.ID, "refine", "input", `{"visits":{"refine":1},"ask":{"key":"ask#1","message":"?","questions":["q1"]}}`)
	if err := post(run.ID, protocol.Decision{Approved: true, Answers: []string{"a1"}}); err != nil {
		t.Fatal(err)
	}
	update(run.ID, "refine", "input", `{"visits":{"refine":2},"ask":{"key":"ask#2","message":"?","questions":["q1"]}}`)
	expect409(run.ID, protocol.Decision{Key: "ask#1", Approved: true}, `decision key "ask#1" is stale; run is waiting for "ask#2"`)
	if err := post(run.ID, protocol.Decision{Key: "ask#2", Approved: true, Answers: []string{"a2"}}); err != nil {
		t.Fatal(err)
	}
	if d := decisions(run.ID); len(d) != 3 || d["ask#1"].Answers[0] != "a1" || d["ask#2"].Answers[0] != "a2" {
		t.Fatalf("decisions after asks: %+v", d)
	}

	evs, err := s.store.Events(run.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var msgs []string
	for _, e := range evs {
		msgs = append(msgs, e.Message)
	}
	all := strings.Join(msgs, "\n")
	if strings.Count(all, "gate#1 approved: yes") != 1 || strings.Contains(all, "again") || strings.Contains(all, "gate#2") {
		t.Fatalf("events:\n%s", all)
	}

	// Terminal runs take no decisions.
	update(run.ID, "gate", "approval", `{"visits":{"gate":2}}`)
	if err := s.store.SetStatus(run.ID, store.AnyStatus, protocol.StatusFailed, "boom", "test"); err != nil {
		t.Fatal(err)
	}
	before := len(decisions(run.ID))
	for _, k := range []string{"gate#2", ""} {
		expect409(run.ID, protocol.Decision{Key: k, Approved: true}, "run is not waiting for approval or answers")
	}
	if n := len(decisions(run.ID)); n != before {
		t.Fatalf("failed run stored a decision: %d -> %d", before, n)
	}

	cancelled, err := s.store.CreateRun("acme", "ACME-2", "t", "", "", protocol.StatusQueued, nil)
	if err != nil || cancelled == nil {
		t.Fatalf("create run: %v", err)
	}
	if err := s.store.SetStatus(cancelled.ID, store.AnyStatus, protocol.StatusCancelled, "", "test"); err != nil {
		t.Fatal(err)
	}
	expectNotWaiting(cancelled.ID, "cancelled")
}

// TestDecisionRequestChanges: "request changes" needs feedback, is stored as
// not approved with changes=true and reaches the worker's control; after the
// run stops again at the next visit, the old key is stale.
func TestDecisionRequestChanges(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "acme")
	writeFile(t, filepath.Join(proj, "project.yaml"), "id: acme\ntracker: {type: none}\n")
	writeFile(t, filepath.Join(proj, "workflow.yaml"), "steps:\n  - {id: spec, type: task.update}\n")
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("b", 20)
	t.Setenv("T_ADMIN", adminTok)
	t.Setenv("T_W1", wTok)
	cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:T_ADMIN", Workers: map[string]string{"w1": "osenv:T_W1"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx := context.Background()
	admin := client.New(ts.URL, adminTok)
	worker := client.New(ts.URL, wTok)

	run, err := s.store.CreateRun("acme", "ACME-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil || run == nil {
		t.Fatalf("create run: %v", err)
	}
	if l, err := s.store.Lease("w1", "", []string{"acme"}, time.Minute, time.Minute, nil); err != nil || l == nil {
		t.Fatalf("lease: %v %v", l, err)
	}
	wait := func(visit string) {
		t.Helper()
		if err := s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "spec",
			WaitingFor: "approval", State: []byte(`{"visits":{"spec":` + visit + `},"review":{"key":"spec#` + visit + `","changes":true}}`)}); err != nil {
			t.Fatal(err)
		}
	}
	post := func(d protocol.Decision) error {
		_, err := admin.Do(ctx, "POST", "/api/runs/"+run.ID+"/decision", d, nil)
		return err
	}

	// Change requests only where the gate accepts them: not on ask inputs,
	// not on approvals without changes_to.
	for _, st := range []struct{ waiting, state string }{
		{"input", `{"visits":{"spec":1},"ask":{"key":"ask#1","message":"?","questions":["q"]},"review":{"key":"spec#1","changes":true}}`},
		{"approval", `{"visits":{"spec":1},"review":{"key":"spec#1","changes":false}}`},
		{"approval", `{"visits":{"spec":1}}`},
	} {
		if err := s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "spec",
			WaitingFor: st.waiting, State: []byte(st.state)}); err != nil {
			t.Fatal(err)
		}
		err := post(protocol.Decision{Changes: true, Comment: "x"})
		if err == nil || !strings.Contains(err.Error(), ": 409 ") || !strings.Contains(err.Error(), "does not accept change requests") {
			t.Fatalf("%s %s: %v", st.waiting, st.state, err)
		}
	}
	if c, _ := s.store.Control(run.ID); len(c.Decisions) != 0 {
		t.Fatalf("decisions stored: %+v", c.Decisions)
	}

	wait("1")
	for _, c := range []string{"", "   "} {
		if err := post(protocol.Decision{Key: "spec#1", Changes: true, Comment: c}); err == nil || !strings.Contains(err.Error(), ": 400 ") {
			t.Fatalf("changes without feedback %q: %v", c, err)
		}
	}
	if err := post(protocol.Decision{Key: "spec#1", Approved: true, Changes: true, Comment: " add tests "}); err != nil {
		t.Fatal(err)
	}
	var c protocol.Control
	if _, err := worker.Do(ctx, "GET", "/api/worker/runs/"+run.ID+"/control", nil, &c); err != nil {
		t.Fatal(err)
	}
	if d := c.Decisions["spec#1"]; !d.Changes || d.Approved || d.Comment != "add tests" {
		t.Fatalf("control decision = %+v", d)
	}

	wait("2")
	err = post(protocol.Decision{Key: "spec#1", Approved: true})
	if err == nil || !strings.Contains(err.Error(), ": 409 ") || !strings.Contains(err.Error(), "stale") {
		t.Fatalf("stale key after changes: %v", err)
	}
	if err := post(protocol.Decision{Key: "spec#2", Approved: true}); err != nil {
		t.Fatal(err)
	}
	evs, _ := s.store.Events(run.ID, 0, 0)
	var all []string
	for _, e := range evs {
		all = append(all, e.Message)
	}
	if !strings.Contains(strings.Join(all, "\n"), "spec#1 changes requested: add tests") {
		t.Fatalf("events:\n%s", strings.Join(all, "\n"))
	}
}

// TestDecisionRepeatedSameKey: a notification action delivered twice posts
// the same decision (with the push's approval_key) twice: 204, then 409.
func TestDecisionRepeatedSameKey(t *testing.T) {
	e := newAdminStatusEnv(t)
	run := e.create(protocol.StatusQueued)
	if l, err := e.s.store.Lease("w1", "", []string{"acme"}, time.Minute, time.Minute, nil); err != nil || l == nil || l.ID != run.ID {
		t.Fatalf("lease: %v %v", l, err)
	}
	if err := e.s.store.UpdateRun(run.ID, "w1", protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "gate",
		WaitingFor: "approval", State: []byte(`{"visits":{"gate":2}}`)}); err != nil {
		t.Fatal(err)
	}
	d := protocol.Decision{Key: "gate#2", Approved: true}
	if code := e.post(e.adminTok, "/api/runs/"+run.ID+"/decision", d, nil); code != 204 {
		t.Fatalf("first: %d, want 204", code)
	}
	if code := e.post(e.adminTok, "/api/runs/"+run.ID+"/decision", d, nil); code != 409 {
		t.Fatalf("second: %d, want 409", code)
	}
}
