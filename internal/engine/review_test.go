package engine

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

func init() { decisionPoll = 5 * time.Millisecond }

// reviewWorkflow mirrors the initech workflow: refine -> ask -> spec -> implement,
// with no approval step of its own.
const reviewWorkflow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: refine
    type: agent
    with:
      prompt: "REFINE {{.Task.Title}}{{if .Steps.ask}} ANSWERS {{.Steps.ask.answers_md}}{{end}}"
      session: '{{if .Steps.ask}}continue{{else}}new{{end}}'
      session_key: refine
      output: json
    max_visits: 4
  - id: ask
    type: ask
    when: "{{and (not .Steps.refine.ready) (gt (len0 .Steps.refine.questions) 0)}}"
    with: {questions_from: refine}
    next: refine
  - id: spec
    type: task.update
    with: {title: "{{.Steps.refine.title}}", description: "{{.Steps.refine.spec}}", sync: description}
  - id: implement
    type: agent
    with: {prompt: "IMPLEMENT\n{{.Task.Description}}"}
`

const readySpec = "```json\n{\"ready\": true, \"title\": \"T\", \"spec\": \"## Goal\\nthe spec\"}\n```"
const askSpec = "```json\n{\"ready\": false, \"questions\": [\"Which DB?\"]}\n```"

// decider answers every wait (approval/input) synchronously from Update with
// the next scripted decision, recording the keys and whether implement had
// already run when the run stopped.
type decider struct {
	mu        sync.Mutex
	approvals []protocol.Decision
	keys      []string
	reviews   []ReviewState
	implBy    []bool
}

func (d *decider) install(rep *memReporter, ag *fakeAgent) {
	inner := rep
	hook := func(u protocol.RunUpdate) {
		if u.WaitingFor != "approval" && u.WaitingFor != "input" {
			return
		}
		var st State
		json.Unmarshal(u.State, &st)
		d.mu.Lock()
		defer d.mu.Unlock()
		impl := false
		for _, c := range ag.calls {
			impl = impl || strings.HasPrefix(c, "IMPLEMENT")
		}
		if u.WaitingFor == "input" {
			d.keys = append(d.keys, st.Ask.Key)
			inner.control.Decisions[st.Ask.Key] = protocol.Decision{Approved: true, Answers: []string{"postgres"}}
			return
		}
		key := st.Review.Key
		d.keys = append(d.keys, key)
		d.reviews = append(d.reviews, *st.Review)
		d.implBy = append(d.implBy, impl)
		if len(d.approvals) == 0 {
			return // left waiting
		}
		inner.control.Decisions[key] = d.approvals[0]
		d.approvals = d.approvals[1:]
	}
	rep.hook = hook
}

func runReview(t *testing.T, wf, project string, origin string, act func(p string) string, ds ...protocol.Decision) (*Engine, *fakeAgent, *fakeTracker, *decider, string, error) {
	t.Helper()
	ag := &fakeAgent{act: func(_, p string) string { return act(p) }}
	var files map[string]string
	if project != "" {
		files = map[string]string{"project.yaml": project}
	}
	e, rep, tr := setup(t, wf, files, &fakeVCS{origin: newOrigin(t)}, ag)
	e.State.Task.Origin = origin
	e.State.Task.Description = "original text"
	d := &decider{approvals: ds}
	d.install(rep, ag)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	status, err := e.Execute(ctx)
	return e, ag, tr, d, status, err
}

func refineThenDone(p string) string {
	if strings.HasPrefix(p, "REFINE") {
		return readySpec
	}
	return "done"
}

func implementPrompt(ag *fakeAgent) string {
	for _, c := range ag.calls {
		if strings.HasPrefix(c, "IMPLEMENT") {
			return c
		}
	}
	return ""
}

// Inbox run in a workflow without approval stops after the spec is saved and
// nothing runs before the decision; the approval comment reaches implement.
func TestSpecReviewStopsInboxRun(t *testing.T) {
	e, ag, tr, d, status, err := runReview(t, reviewWorkflow, "", model.OriginIngest, refineThenDone,
		protocol.Decision{Approved: true, Comment: "use the new table"})
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if strings.Join(d.keys, ",") != "spec#1" || d.implBy[0] || !d.reviews[0].Changes || d.reviews[0].Message != SpecReviewMessage {
		t.Fatalf("keys=%v implBy=%v reviews=%+v", d.keys, d.implBy, d.reviews)
	}
	if len(tr.updates) != 1 {
		t.Fatalf("tracker updates = %d", len(tr.updates))
	}
	impl := implementPrompt(ag)
	if !strings.Contains(impl, "the spec\n\n**Notas do usuário na aprovação:**\nuse the new table") || !strings.Contains(impl, "original text") {
		t.Fatalf("implement prompt lacks approval notes:\n%s", impl)
	}
	if e.State.Review != nil {
		t.Fatalf("review state not cleared: %+v", e.State.Review)
	}
}

func TestSpecReviewApproveWithoutComment(t *testing.T) {
	_, ag, _, _, status, err := runReview(t, reviewWorkflow, "", model.OriginIngest, refineThenDone, protocol.Decision{Approved: true})
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if impl := implementPrompt(ag); strings.Contains(impl, "Notas do usuário") || !strings.Contains(impl, "the spec") {
		t.Fatalf("implement prompt:\n%s", impl)
	}
}

// Regression (#63): refine(questions) -> ask(answers) -> refine(ready) ->
// task.update must still stop for the review.
func TestSpecReviewAfterQuestions(t *testing.T) {
	act := func(p string) string {
		switch {
		case strings.Contains(p, "ANSWERS"):
			return readySpec
		case strings.HasPrefix(p, "REFINE"):
			return askSpec
		}
		return "done"
	}
	_, _, _, d, status, err := runReview(t, reviewWorkflow, "", model.OriginIngest, act, protocol.Decision{Approved: true})
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if strings.Join(d.keys, ",") != "ask#1,spec#1" || d.implBy[0] {
		t.Fatalf("keys=%v implBy=%v", d.keys, d.implBy)
	}
}

// Request changes: back to refine with the feedback in the prompt and the
// same session; the spec is re-saved and the run stops again with spec#2.
func TestSpecReviewRequestChanges(t *testing.T) {
	act := func(p string) string {
		if strings.HasPrefix(p, "REFINE") {
			if strings.Contains(p, "add tests") {
				return "```json\n{\"ready\": true, \"title\": \"T2\", \"spec\": \"## Goal\\nspec v2\"}\n```"
			}
			return readySpec
		}
		return "done"
	}
	e, ag, tr, d, status, err := runReview(t, reviewWorkflow, "", model.OriginIngest, act,
		protocol.Decision{Changes: true, Comment: "add tests"}, protocol.Decision{Approved: true})
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if strings.Join(d.keys, ",") != "spec#1,spec#2" || d.implBy[0] || d.implBy[1] {
		t.Fatalf("keys=%v implBy=%v", d.keys, d.implBy)
	}
	if len(ag.calls) != 3 {
		t.Fatalf("calls = %v", ag.calls)
	}
	second := ag.reqs[1]
	if !strings.Contains(second.Prompt, "# Feedback do usuário sobre a spec\nadd tests") || second.SessionID != "s1" {
		t.Fatalf("refine after changes: session=%q prompt=%q", second.SessionID, second.Prompt)
	}
	if len(tr.updates) != 2 || !strings.Contains(*tr.updates[1].Description, "spec v2") {
		t.Fatalf("tracker updates = %+v", tr.updates)
	}
	if impl := implementPrompt(ag); !strings.Contains(impl, "spec v2") || strings.Contains(impl, "Feedback") {
		t.Fatalf("implement prompt:\n%s", impl)
	}
	if e.State.SpecFeedback != "" || e.State.FeedbackStep != "" {
		t.Fatalf("feedback not cleared: %q %q", e.State.SpecFeedback, e.State.FeedbackStep)
	}
}

// After changes the refine may ask questions again: ask, refine, then the
// review gate again.
func TestSpecReviewChangesThenQuestions(t *testing.T) {
	act := func(p string) string {
		switch {
		case strings.Contains(p, "ANSWERS"):
			return readySpec
		case strings.Contains(p, "Feedback do usuário"):
			return askSpec
		case strings.HasPrefix(p, "REFINE"):
			return readySpec
		}
		return "done"
	}
	_, _, _, d, status, err := runReview(t, reviewWorkflow, "", model.OriginIngest, act,
		protocol.Decision{Changes: true, Comment: "what about the db?"}, protocol.Decision{Approved: true})
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if strings.Join(d.keys, ",") != "spec#1,ask#1,spec#2" {
		t.Fatalf("keys=%v", d.keys)
	}
}

func TestSpecReviewReject(t *testing.T) {
	_, ag, _, _, status, err := runReview(t, reviewWorkflow, "", model.OriginIngest, refineThenDone,
		protocol.Decision{Approved: false, Comment: "no"})
	if status != protocol.StatusFailed || err == nil || !strings.Contains(err.Error(), "rejected: no") {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if implementPrompt(ag) != "" {
		t.Fatal("implement ran after rejection")
	}
}

// The adjustments loop shares refine's max_visits: exceeding it fails the run.
func TestSpecReviewChangesLoopLimit(t *testing.T) {
	var ds []protocol.Decision
	for i := 0; i < 6; i++ {
		ds = append(ds, protocol.Decision{Changes: true, Comment: "again"})
	}
	_, _, _, d, status, err := runReview(t, reviewWorkflow, "", model.OriginIngest, refineThenDone, ds...)
	if status != protocol.StatusFailed || err == nil || !strings.Contains(err.Error(), "loop limit: step refine") {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if len(d.keys) != 4 {
		t.Fatalf("keys = %v", d.keys)
	}
}

// Tracker intake / manual runs, error reports and autopilot never stop, nor
// does an Inbox run when review_spec is off.
func TestSpecReviewSkipped(t *testing.T) {
	for _, origin := range []string{"", model.OriginErrorReport, model.OriginAutopilot} {
		_, ag, _, d, status, err := runReview(t, reviewWorkflow, "", origin, refineThenDone)
		if err != nil || status != protocol.StatusSucceeded || len(d.keys) != 0 || implementPrompt(ag) == "" {
			t.Fatalf("origin %q: status=%s err=%v keys=%v", origin, status, err, d.keys)
		}
	}
	project := `
id: demo
tracker: {type: none}
ingest: {review_spec: false}
repos:
  - {name: app, type: github, owner: o, repo: r, token: secret:T}
`
	_, _, _, d, status, err := runReview(t, reviewWorkflow, project, model.OriginIngest, refineThenDone)
	if err != nil || status != protocol.StatusSucceeded || len(d.keys) != 0 {
		t.Fatalf("review_spec false: status=%s err=%v keys=%v", status, err, d.keys)
	}
}

// A workflow keeping its own approval after task.update stops only once, and
// that approval accepts changes when it declares changes_to.
func TestExplicitApprovalChangesTo(t *testing.T) {
	wf := strings.Replace(reviewWorkflow, "  - id: implement\n", `  - id: go_ahead
    type: approval
    when: '{{eq .Task.Origin "ingest"}}'
    with: {message: "Spec pronta", changes_to: refine}
  - id: implement
`, 1)
	act := func(p string) string {
		if strings.HasPrefix(p, "REFINE") && strings.Contains(p, "more detail") {
			return "```json\n{\"ready\": true, \"title\": \"T\", \"spec\": \"spec v2\"}\n```"
		}
		return refineThenDone(p)
	}
	_, ag, _, d, status, err := runReview(t, wf, "", model.OriginIngest, act,
		protocol.Decision{Changes: true, Comment: "more detail"}, protocol.Decision{Approved: true, Comment: "ok"})
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if strings.Join(d.keys, ",") != "go_ahead#1,go_ahead#2" || !d.reviews[0].Changes {
		t.Fatalf("keys=%v reviews=%+v", d.keys, d.reviews)
	}
	if impl := implementPrompt(ag); !strings.Contains(impl, "spec v2\n\n**Notas do usuário na aprovação:**\nok") {
		t.Fatalf("implement prompt:\n%s", impl)
	}
}

// Without changes_to, requesting changes on an explicit approval rejects.
func TestExplicitApprovalWithoutChangesTo(t *testing.T) {
	wf := strings.Replace(reviewWorkflow, "  - id: implement\n", "  - {id: go_ahead, type: approval}\n  - id: implement\n", 1)
	_, _, _, d, status, err := runReview(t, wf, "", model.OriginIngest, refineThenDone,
		protocol.Decision{Changes: true, Comment: "more"})
	if status != protocol.StatusFailed || err == nil || !strings.Contains(err.Error(), "não aceita ajustes") {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if strings.Join(d.keys, ",") != "go_ahead#1" || d.reviews[0].Changes {
		t.Fatalf("keys=%v reviews=%+v", d.keys, d.reviews)
	}
}

// A worker restart while waiting for the review keeps the same key and does
// not sync the spec to the tracker again.
func TestSpecReviewSurvivesRestart(t *testing.T) {
	ag := &fakeAgent{act: func(_, p string) string { return refineThenDone(p) }}
	e, rep, tr := setup(t, reviewWorkflow, nil, &fakeVCS{origin: newOrigin(t)}, ag)
	e.State.Task.Origin = model.OriginIngest
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan string, 1)
	go func() {
		st, _ := e.Execute(ctx)
		done <- st
	}()
	for !strings.Contains(strings.Join(rep.snapshot(), "\n"), "waiting for approval") {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if st := <-done; st != protocol.StatusCancelled {
		t.Fatalf("stop status = %s", st)
	}
	raw, _ := json.Marshal(e.State)
	st, err := LoadState(raw)
	if err != nil || st.Review == nil || st.Review.Key != "spec#1" {
		t.Fatalf("persisted review = %+v err=%v", st.Review, err)
	}
	e.State = st
	rep.mu.Lock()
	rep.control.Decisions["spec#1"] = protocol.Decision{Approved: true}
	rep.mu.Unlock()
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("resume: status=%s err=%v", status, err)
	}
	if len(tr.updates) != 1 || e.State.Visits["spec"] != 1 {
		t.Fatalf("updates=%d visits=%v", len(tr.updates), e.State.Visits)
	}
}

// An approval after task.update whose `when` excludes Inbox runs (e.g.
// autopilot-only) does not replace the built-in review (PR #72 review).
func TestSpecReviewKeptWhenExplicitApprovalSkipped(t *testing.T) {
	wf := strings.Replace(reviewWorkflow, "  - id: implement\n", `  - id: go_ahead
    type: approval
    when: '{{eq .Task.Origin "autopilot"}}'
  - id: implement
`, 1)
	_, _, _, d, status, err := runReview(t, wf, "", model.OriginIngest, refineThenDone, protocol.Decision{Approved: true})
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if strings.Join(d.keys, ",") != "spec#1" || d.implBy[0] {
		t.Fatalf("keys=%v implBy=%v", d.keys, d.implBy)
	}
	// Autopilot runs stop at the explicit approval instead.
	_, _, _, d, status, err = runReview(t, wf, "", model.OriginAutopilot, refineThenDone, protocol.Decision{Approved: true})
	if err != nil || status != protocol.StatusSucceeded || strings.Join(d.keys, ",") != "go_ahead#1" {
		t.Fatalf("autopilot: status=%s err=%v keys=%v", status, err, d.keys)
	}
}

// Approvals that do not review the spec (later gates) keep their comment out
// of Task.Description.
func TestLaterApprovalCommentNotInSpec(t *testing.T) {
	wf := reviewWorkflow + `  - {id: merge_gate, type: approval}
  - id: after
    type: agent
    with: {prompt: "AFTER\n{{.Task.Description}}"}
`
	_, ag, _, d, status, err := runReview(t, wf, "", "", refineThenDone, protocol.Decision{Approved: true, Comment: "ship it"})
	if err != nil || status != protocol.StatusSucceeded || strings.Join(d.keys, ",") != "merge_gate#1" {
		t.Fatalf("status=%s err=%v keys=%v", status, err, d.keys)
	}
	last := ag.calls[len(ag.calls)-1]
	if !strings.HasPrefix(last, "AFTER") || strings.Contains(last, "ship it") || strings.Contains(last, "Notas do usuário") {
		t.Fatalf("after prompt:\n%s", last)
	}
}

func TestResetForRetryClearsFeedback(t *testing.T) {
	for _, from := range []string{"@start", "refine"} {
		st := NewState(model.Task{Key: "K"}, "app")
		st.Visits["refine"], st.InStep = 2, "spec"
		st.Review = &ReviewState{Key: "spec#2", Changes: true}
		st.SpecFeedback, st.FeedbackStep = "add tests", "refine"
		st.ResetForRetry(from)
		if st.Review != nil || st.SpecFeedback != "" || st.FeedbackStep != "" || len(st.Visits) != 0 || st.InStep != "" {
			t.Fatalf("%s: state after reset = %+v", from, st)
		}
	}
	st := NewState(model.Task{Key: "K"}, "app")
	st.SpecFeedback, st.FeedbackStep = "x", "refine"
	st.ResetForRetry("") // plain resume keeps everything
	if st.SpecFeedback != "x" {
		t.Fatal("resume dropped feedback")
	}
}
