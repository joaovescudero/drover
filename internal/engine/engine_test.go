package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
	"github.com/joaovescudero/drover/internal/workspace"
)

// ---------------------------------------------------------------- fakes

type fakeVCS struct {
	mu          sync.Mutex
	origin      string
	pr          *model.PullRequest
	comments    []model.Comment
	replies     []string
	checks      []string // successive Checks() states
	merged      bool
	gitOrigin   string
	beforeMerge func() error // optional hook; an error fails Merge
	getPRErr    func() error // optional hook; an error fails GetPR
	conflicts   int          // GetPR reports merge conflicts this many times
}

func (f *fakeVCS) CloneURL() string                 { return f.origin }
func (f *fakeVCS) GitCredentials() (string, string) { return "u", "p" }
func (f *fakeVCS) FindOpenPR(ctx context.Context, b string) (*model.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pr != nil && f.pr.Branch == b {
		cp := *f.pr
		return &cp, nil
	}
	return nil, nil
}
func (f *fakeVCS) OpenPR(ctx context.Context, o model.PROptions) (*model.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pr = &model.PullRequest{ID: "7", Number: 7, URL: "https://example/pr/7", Branch: o.Branch, Base: o.Base, State: "open", Title: o.Title}
	cp := *f.pr
	return &cp, nil
}
func (f *fakeVCS) GetPR(ctx context.Context, id string) (*model.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getPRErr != nil {
		if err := f.getPRErr(); err != nil {
			return nil, err
		}
	}
	cp := *f.pr
	cp.HeadSHA = headOf(f.origin, f.pr.Branch)
	cp.Merged = f.merged
	if f.conflicts > 0 {
		f.conflicts--
		cp.Conflicts = true
	}
	return &cp, nil
}
func (f *fakeVCS) Checks(ctx context.Context, pr *model.PullRequest) (model.CheckStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := model.CheckSuccess
	if len(f.checks) > 0 {
		st, f.checks = f.checks[0], f.checks[1:]
	}
	cs := model.CheckStatus{State: st, Checks: []model.Check{{Name: "ci/test", Status: "completed", Conclusion: map[string]string{"failure": "failure"}[st], Summary: "boom"}}}
	return cs, nil
}
func (f *fakeVCS) Reviews(ctx context.Context, pr *model.PullRequest) ([]model.Review, error) {
	return nil, nil
}
func (f *fakeVCS) Comments(ctx context.Context, pr *model.PullRequest) ([]model.Comment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.Comment(nil), f.comments...), nil
}
func (f *fakeVCS) Comment(ctx context.Context, pr *model.PullRequest, body string) error { return nil }
func (f *fakeVCS) Reply(ctx context.Context, pr *model.PullRequest, c model.Comment, body string, resolve bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = append(f.replies, c.ID+":"+body)
	return nil
}
func (f *fakeVCS) Merge(ctx context.Context, pr *model.PullRequest, m string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beforeMerge != nil {
		if err := f.beforeMerge(); err != nil {
			return err
		}
	}
	f.merged = true
	return nil
}

func (f *fakeVCS) ClosePR(ctx context.Context, pr *model.PullRequest) error { return nil }
func (f *fakeVCS) SetPRBase(ctx context.Context, pr *model.PullRequest, base string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pr.Base = base
	return nil
}

func headOf(origin, branch string) string {
	out, _ := exec.Command("git", "-C", origin, "rev-parse", "refs/heads/"+branch).Output()
	return strings.TrimSpace(string(out))
}

// fakeAgent edits files according to a script keyed by prompt content.
type fakeAgent struct {
	calls []string
	reqs  []agent.Request
	act   func(dir, prompt string) string // returns output
	kept  bool                            // results come back KeptAtDeadline
}

func (a *fakeAgent) Run(ctx context.Context, r agent.Request, on func(agent.Event)) (*agent.Result, error) {
	a.calls = append(a.calls, r.Prompt)
	a.reqs = append(a.reqs, r)
	return &agent.Result{Output: a.act(r.Dir, r.Prompt), SessionID: fmt.Sprintf("s%d", len(a.calls)), CostUSD: 0.01,
		KeptAtDeadline: a.kept}, nil
}

type fakeTracker struct {
	transitions, comments []string
	updates               []model.TaskUpdate
}

func (t *fakeTracker) ListReady(context.Context) ([]model.Task, error) { return nil, nil }
func (t *fakeTracker) Get(_ context.Context, k string) (model.Task, error) {
	return model.Task{Key: k}, nil
}
func (t *fakeTracker) Transition(_ context.Context, k, to string) error {
	t.transitions = append(t.transitions, to)
	return nil
}
func (t *fakeTracker) Comment(_ context.Context, _ string, body string) error {
	t.comments = append(t.comments, body)
	return nil
}
func (t *fakeTracker) Create(_ context.Context, d model.TaskDraft) (model.Task, error) {
	return model.Task{Key: "NEW-1", Title: d.Title}, nil
}
func (t *fakeTracker) Update(_ context.Context, _ string, u model.TaskUpdate) error {
	t.updates = append(t.updates, u)
	return nil
}

type memReporter struct {
	mu      sync.Mutex
	events  []string
	updates []protocol.RunUpdate
	control protocol.Control
	hook    func(protocol.RunUpdate) // called under the lock on every Update
}

func (r *memReporter) Event(step, kind, msg string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, fmt.Sprintf("[%s] %s %s", step, kind, msg))
}
func (r *memReporter) Update(u protocol.RunUpdate) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updates = append(r.updates, u)
	if r.hook != nil {
		r.hook(u)
	}
	return nil
}
func (r *memReporter) Control(context.Context) (protocol.Control, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.control, nil
}

// ---------------------------------------------------------------- helpers

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// newOrigin creates a bare repo with one commit on main.
func newOrigin(t *testing.T) string {
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")
	git(t, root, "init", "--bare", "-b", "main", origin)
	git(t, root, "init", "-b", "main", seed)
	os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-m", "init")
	git(t, seed, "remote", "add", "origin", origin)
	git(t, seed, "push", "origin", "main")
	return origin
}

func setup(t *testing.T, workflowYAML string, files map[string]string, fv *fakeVCS, ag *fakeAgent) (*Engine, *memReporter, *fakeTracker) {
	t.Helper()
	all := map[string]string{
		"project.yaml": `
id: demo
tracker: {type: none}
repos:
  - {name: app, type: github, owner: o, repo: r, token: secret:T, commands: {test: "test -f feature.txt"}}
git: {author_name: Bot, author_email: bot@example.com}
`,
		"workflow.yaml": workflowYAML,
	}
	for k, v := range files {
		all[k] = v
	}
	b, err := config.BundleFromFiles(all)
	if err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	layout := workspace.NewLayout(data, "demo")
	if err := layout.Ensure(&b.Project); err != nil {
		t.Fatal(err)
	}
	sec := secrets.NewStatic("demo", map[string]string{"T": "tok"})
	env, err := workspace.NewEnv(&b.Project, layout, sec)
	if err != nil {
		t.Fatal(err)
	}
	rep := &memReporter{control: protocol.Control{Decisions: map[string]protocol.Decision{}}}
	tr := &fakeTracker{}
	e := &Engine{
		RunID: "run1", Bundle: b, Project: &b.Project, Workflow: b.WorkflowFor(""),
		State:  NewState(model.Task{Key: "DEMO-1", Title: "Add the feature"}, ""),
		Layout: layout, Env: env, Secrets: sec, Tracker: tr, Agent: ag, Reporter: rep,
		NewVCS: func(config.RepoConfig, *secrets.Resolver) (vcs.Provider, error) { return fv, nil },
	}
	var _ tracker.Tracker = tr
	return e, rep, tr
}

// ---------------------------------------------------------------- tests

const fullFlow = `
steps:
  - {id: start, type: tracker.transition, with: {to: in_progress}}
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement {{.Task.Key}}", output: json}
  - id: test
    type: shell
    with: {run: "{{.Repo.Commands.test}}"}
    on_failure: fix_tests
  - {id: push, type: git.commit_push, with: {require_changes: true}, next: pr}
  - id: fix_tests
    type: agent
    with: {prompt: "fix tests: {{.Steps.test.output}}", session: continue}
    next: test
    max_visits: 2
  - {id: pr, type: vcs.open_pr, with: {body: "body"}}
  - id: review
    type: vcs.wait_review
    with: {authors: [bot], timeout: 4s, interval: 10ms, settle: 0s}
  - id: fix_review
    type: agent
    when: "{{gt .Steps.review.count 0}}"
    with: {prompt: "fix review {{.Steps.review.comments_md}}", output: json}
  - id: push_fix
    type: git.commit_push
    when: "{{gt .Steps.review.count 0}}"
  - id: reply
    type: vcs.reply_comments
    when: "{{gt .Steps.review.count 0}}"
    with: {from: review, replies_from: fix_review}
    next: review
  - id: checks
    type: vcs.wait_checks
    with: {interval: 10ms, timeout: 2s}
    on_failure: fix_ci
  - {id: merge, type: vcs.merge, next: end}
  - id: fix_ci
    type: agent
    with: {prompt: "fix ci {{join \", \" .Steps.checks.failed}}"}
  - {id: push_ci, type: git.commit_push, next: checks}
`

func TestFullFlow(t *testing.T) {
	origin := newOrigin(t)
	fv := &fakeVCS{origin: origin, checks: []string{model.CheckPending, model.CheckFailure, model.CheckSuccess}}
	ag := &fakeAgent{}
	ag.act = func(dir, prompt string) string {
		switch {
		case strings.HasPrefix(prompt, "implement"):
			// first attempt forgets the file the test checks for
			os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644)
			return "done\n```json\n{\"summary\": \"added main\"}\n```"
		case strings.HasPrefix(prompt, "fix tests"):
			os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("ok\n"), 0o644)
			return "fixed"
		case strings.HasPrefix(prompt, "fix review"):
			os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
			return "```json\n{\"replies\": {\"c1\": \"Fixed: added main()\"}}\n```"
		case strings.HasPrefix(prompt, "fix ci"):
			os.WriteFile(filepath.Join(dir, "ci.txt"), []byte("x\n"), 0o644)
			return "ci fixed"
		}
		t.Fatalf("unexpected prompt %q", prompt)
		return ""
	}
	e, rep, tr := setup(t, fullFlow, nil, fv, ag)

	// The review bot comments once, right after the PR is opened.
	go func() {
		for {
			time.Sleep(5 * time.Millisecond)
			fv.mu.Lock()
			if fv.pr != nil && len(fv.comments) == 0 {
				fv.comments = append(fv.comments, model.Comment{ID: "c1", Kind: model.CommentInline, Author: "review-bot[bot]",
					Body: "main.go has no main func", Path: "main.go", Line: 1, CreatedAt: time.Now().Add(time.Second)})
				fv.mu.Unlock()
				return
			}
			fv.mu.Unlock()
		}
	}()

	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if !fv.merged {
		t.Fatal("PR not merged")
	}
	if len(fv.replies) != 1 || !strings.Contains(fv.replies[0], "c1:Fixed: added main()") || !strings.Contains(fv.replies[0], Marker) {
		t.Fatalf("replies = %v", fv.replies)
	}
	if got := strings.Join(tr.transitions, ","); got != "in_progress" {
		t.Fatalf("transitions = %s", got)
	}
	st := e.State
	if st.Visits["fix_tests"] != 1 || st.Visits["review"] != 2 || st.Visits["fix_ci"] != 1 || st.Visits["checks"] != 2 {
		t.Fatalf("visits = %v", st.Visits)
	}
	if st.Branch != "ai/demo-1-add-the-feature" {
		t.Fatalf("branch = %s", st.Branch)
	}
	// Branch on origin has implement + review fix + ci fix commits.
	out, _ := exec.Command("git", "-C", origin, "rev-list", "--count", "main.."+st.Branch).Output()
	if strings.TrimSpace(string(out)) != "3" {
		t.Fatalf("commits on branch = %s", out)
	}
	if st.CostUSD < 0.039 {
		t.Fatalf("cost not accumulated: %v", st.CostUSD)
	}
	// Every agent call reaches the control plane once, tagged with its step.
	ids, calls := map[string]bool{}, 0
	for _, u := range rep.updates {
		for _, c := range u.Calls {
			if ids[c.ID] || c.Step == "" {
				t.Fatalf("call %+v sent twice or without step", c)
			}
			ids[c.ID] = true
			calls++
		}
	}
	if calls != len(ag.calls) {
		t.Fatalf("usage records = %d, agent calls = %d", calls, len(ag.calls))
	}
	// persisted state round-trips
	last := rep.updates[len(rep.updates)-1]
	if last.Status != protocol.StatusSucceeded || last.PRURL == "" {
		t.Fatalf("last update = %+v", last)
	}
	if _, err := LoadState(last.State); err != nil {
		t.Fatal(err)
	}
}

func TestLoopLimitFailsRun(t *testing.T) {
	origin := newOrigin(t)
	ag := &fakeAgent{act: func(dir, p string) string { return "nothing" }}
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: test
    type: shell
    with: {run: "exit 1"}
    on_failure: fix
  - {id: fix, type: agent, with: {prompt: "fix"}, next: test, max_visits: 2}
`
	e, rep, _ := setup(t, wf, nil, &fakeVCS{origin: origin}, ag)
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || err == nil || !strings.Contains(err.Error(), "loop limit") {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if len(ag.calls) != 2 {
		t.Fatalf("agent calls = %d", len(ag.calls))
	}
}

func TestApprovalAndResume(t *testing.T) {
	origin := newOrigin(t)
	ag := &fakeAgent{act: func(dir, p string) string { return "ok" }}
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: gate, type: approval, with: {message: "ship it?"}, on_failure: rejected}
  - {id: approved, type: set, with: {vars: {result: yes}}, next: end}
  - {id: rejected, type: set, with: {vars: {result: no}}}
`
	e, rep, _ := setup(t, wf, nil, &fakeVCS{origin: origin}, ag)
	rep.control.Decisions["gate#1"] = protocol.Decision{Approved: false, Comment: "not yet"}
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded || e.State.Vars["result"] != "no" {
		t.Fatalf("status=%s err=%v vars=%v", status, err, e.State.Vars)
	}
	if e.State.Steps["gate"]["comment"] != "not yet" {
		t.Fatalf("gate output = %v", e.State.Steps["gate"])
	}

	// Simulate a resume from persisted state at the gate (e.g. worker restart).
	raw, _ := json.Marshal(e.State)
	st, _ := LoadState(raw)
	st.Cursor, st.Visits = "gate", map[string]int{"prepare": 1}
	e.State = st
	rep.control.Decisions["gate#1"] = protocol.Decision{Approved: true}
	status, err = e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded || e.State.Vars["result"] != "yes" {
		t.Fatalf("resume: status=%s err=%v vars=%v", status, err, e.State.Vars)
	}
}

// TestInboxGate: an approval gated on .Task.Origin stops Inbox runs only.
func TestInboxGate(t *testing.T) {
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: go_ahead
    type: approval
    when: '{{eq .Task.Origin "ingest"}}'
    with: {message: "Spec ready"}
  - {id: implement, type: set, with: {vars: {implemented: yes}}}
`
	// Without origin (tracker intake / manual run) the gate is skipped.
	e, rep, _ := setup(t, wf, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded || e.State.Vars["implemented"] != "yes" {
		t.Fatalf("status=%s err=%v vars=%v", status, err, e.State.Vars)
	}
	if !strings.Contains(strings.Join(rep.events, "\n"), "[go_ahead] step skipped") {
		t.Fatalf("gate not skipped:\n%s", strings.Join(rep.events, "\n"))
	}

	// Inbox run: waits for approval and does not implement meanwhile.
	e, rep, _ = setup(t, wf, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	e.State.Task.Origin = model.OriginIngest
	done := make(chan string, 1)
	go func() {
		st, _ := e.Execute(context.Background())
		done <- st
	}()
	deadline := time.Now().Add(5 * time.Second)
	waiting := false
	for !waiting && time.Now().Before(deadline) {
		rep.mu.Lock()
		for _, u := range rep.updates {
			if u.WaitingFor == "approval" && u.CurrentStep == "go_ahead" {
				waiting = true
			}
		}
		rep.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if !waiting {
		t.Fatal("run did not wait for approval")
	}
	rep.mu.Lock()
	rep.control.Decisions["go_ahead#1"] = protocol.Decision{Approved: true}
	rep.mu.Unlock()
	select {
	case st := <-done:
		if st != protocol.StatusSucceeded || e.State.Vars["implemented"] != "yes" {
			t.Fatalf("status=%s vars=%v", st, e.State.Vars)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not resume after approval")
	}
}

func TestRefreshTaskKeepsOrigin(t *testing.T) {
	st := NewState(model.Task{Key: "5", Origin: model.OriginIngest}, "")
	st.Spec = "the spec"
	st.RefreshTask(model.Task{Key: "5", Description: "from tracker"})
	if st.Task.Origin != model.OriginIngest {
		t.Fatalf("origin lost: %+v", st.Task)
	}
	if !strings.HasPrefix(st.Task.Description, "the spec") || !strings.Contains(st.Task.Description, "from tracker") {
		t.Fatalf("description = %q", st.Task.Description)
	}
}

func TestCancel(t *testing.T) {
	origin := newOrigin(t)
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: gate, type: approval}
`
	e, rep, _ := setup(t, wf, nil, &fakeVCS{origin: origin}, &fakeAgent{})
	go func() {
		time.Sleep(50 * time.Millisecond)
		rep.mu.Lock()
		rep.control.Cancelled = true
		rep.mu.Unlock()
	}()
	status, _ := e.Execute(context.Background())
	if status != protocol.StatusCancelled {
		t.Fatalf("status = %s", status)
	}
}

func TestRouteRepo(t *testing.T) {
	p := &config.Project{Repos: []config.RepoConfig{
		{Name: "api", Match: config.MatchConfig{Components: []string{"Backend"}}},
		{Name: "web", Match: config.MatchConfig{TitleRegex: `(?i)\b(ui|frontend)\b`}},
		{Name: "infra", Match: config.MatchConfig{Default: true}},
	}}
	cases := map[string]model.Task{
		"api":   {Title: "x", Components: []string{"backend"}},
		"web":   {Title: "Fix UI glitch"},
		"infra": {Title: "something else"},
	}
	for want, task := range cases {
		if got := RouteRepo(p, task); got != want {
			t.Errorf("RouteRepo(%v) = %s, want %s", task, got, want)
		}
	}
}

func TestTemplates(t *testing.T) {
	if got := slug("Fix the Login Button!!"); got != "fix-the-login-button" {
		t.Fatal(got)
	}
	if got := slug("Ação: Corrigir o Botão de Login!!"); got != "acao-corrigir-o-botao-de-login" {
		t.Errorf("slug = %s", got)
	}
	data := map[string]any{"Steps": map[string]any{"r": normalize(map[string]any{"count": 2})}}
	if v, err := render("t", "{{gt .Steps.r.count 0}}", data); err != nil || v != "true" {
		t.Errorf("gt after normalize = %q %v", v, err)
	}
	// join tolerates missing keys, nulls, []string and scalars (a
	// wait_checks error once left .Steps.checks without "failed").
	joinCases := []struct {
		checks map[string]any
		want   string
	}{
		{map[string]any{"ok": false, "error": "x"}, ""},
		{normalize(map[string]any{"failed": []string(nil)}).(map[string]any), ""},
		{map[string]any{"failed": []string{"a", "b"}}, "a, b"},
		{map[string]any{"failed": []any{"lint", "test"}}, "lint, test"},
		{map[string]any{"failed": "solo"}, "solo"},
		{map[string]any{"failed": 3}, "3"},
	}
	for _, c := range joinCases {
		d := map[string]any{"Steps": map[string]any{"checks": c.checks}}
		if v, err := render("t", `{{join ", " .Steps.checks.failed}}`, d); err != nil || v != c.want {
			t.Errorf("join %v = %q %v, want %q", c.checks, v, err, c.want)
		}
	}
	m, err := extractJSON("blah\n```json\n{\"a\": 1, \"b\": {\"c\": \"x\"}}\n```\ntrailing")
	if err != nil || m["a"] != 1 {
		t.Errorf("extractJSON = %v %v", m, err)
	}
}

// The refinement loop: agent finds the task underspecified, asks, the user
// answers, the agent produces a spec, which is synced and fed to implement.
func TestRefinementLoop(t *testing.T) {
	origin := newOrigin(t)
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: refine
    type: agent
    with:
      prompt: "{{if .Steps.ask}}ANSWERS {{.Steps.ask.answers_md}}{{else}}REFINE {{.Task.Title}}{{end}}"
      session: '{{if .Steps.ask}}continue{{else}}new{{end}}'
      session_key: refine
      output: json
    max_visits: 3
  - id: ask
    type: ask
    when: "{{and (not .Steps.refine.ready) (gt (len0 .Steps.refine.questions) 0)}}"
    with: {questions_from: refine, post_to_tracker: true}
    next: refine
  - id: spec
    type: task.update
    with: {title: "{{.Steps.refine.title}}", description: "{{.Steps.refine.spec}}", sync: description}
  - id: implement
    type: agent
    with: {prompt: "IMPLEMENT {{.Task.Title}}\n{{.Task.Description}}", session: continue}
`
	ag := &fakeAgent{}
	var sessions []string
	ag.act = func(dir, p string) string {
		switch {
		case strings.HasPrefix(p, "REFINE"):
			return "```json\n{\"ready\": false, \"questions\": [{\"question\": \"Which DB?\", \"why\": \"schema\", \"options\": [\"pg\", \"mysql\"]}, \"Deadline?\"]}\n```"
		case strings.HasPrefix(p, "ANSWERS"):
			if !strings.Contains(p, "Which DB?") || !strings.Contains(p, "postgres") || !strings.Contains(p, "no answer") {
				t.Errorf("answers prompt missing content: %s", p)
			}
			return "```json\n{\"ready\": true, \"title\": \"Store X in Postgres\", \"spec\": \"## Goal\\nstore x in postgres\"}\n```"
		case strings.HasPrefix(p, "IMPLEMENT"):
			return "done"
		}
		t.Fatalf("unexpected prompt %q", p)
		return ""
	}
	e, rep, tr := setup(t, wf, nil, &fakeVCS{origin: origin}, ag)
	e.State.Task.Description = "do the x thing"
	go func() {
		for {
			time.Sleep(10 * time.Millisecond)
			rep.mu.Lock()
			var last protocol.RunUpdate
			if len(rep.updates) > 0 {
				last = rep.updates[len(rep.updates)-1]
			}
			if last.WaitingFor == "input" {
				var st State
				json.Unmarshal(last.State, &st)
				if st.Ask == nil || len(st.Ask.Questions) != 2 || !strings.Contains(st.Ask.Questions[0], "options: pg | mysql") {
					t.Errorf("ask state = %+v", st.Ask)
				}
				if st.Ask != nil && (len(st.Ask.Items) != 2 ||
					!reflect.DeepEqual(st.Ask.Items[0], AskQuestion{Question: "Which DB?", Why: "schema", Options: []string{"pg", "mysql"}}) ||
					!reflect.DeepEqual(st.Ask.Items[1], AskQuestion{Question: "Deadline?"})) {
					t.Errorf("ask items = %+v", st.Ask.Items)
				}
				rep.control.Decisions[st.Ask.Key] = protocol.Decision{Approved: true, Answers: []string{"postgres", ""}}
				rep.mu.Unlock()
				return
			}
			rep.mu.Unlock()
		}
	}()
	_ = sessions
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if e.State.Visits["refine"] != 2 || e.State.Visits["ask"] != 1 {
		t.Fatalf("visits = %v", e.State.Visits)
	}
	if len(tr.comments) != 1 || !strings.Contains(tr.comments[0], "Which DB?") {
		t.Fatalf("questions not posted to tracker: %v", tr.comments)
	}
	if c := tr.comments[0]; !strings.Contains(c, "1. **Which DB?**\\\n   _schema_\n   - pg\n   - mysql\n2. **Deadline?**\n") {
		t.Fatalf("tracker comment not a nested list: %q", c)
	}
	if len(tr.updates) != 1 || *tr.updates[0].Title != "Store X in Postgres" || !strings.Contains(*tr.updates[0].Description, "do the x thing") {
		t.Fatalf("tracker update = %+v", tr.updates)
	}
	impl := ag.calls[len(ag.calls)-1]
	if !strings.Contains(impl, "Store X in Postgres") || !strings.Contains(impl, "store x in postgres") || !strings.Contains(impl, "do the x thing") {
		t.Fatalf("implement prompt lacks spec: %s", impl)
	}
	if e.State.Ask != nil {
		t.Fatal("ask state not cleared")
	}
	// refine session continued for the 2nd visit, implement used its own session
	if e.State.Sessions["refine"] != "s2" || e.State.Sessions["main"] != "s3" {
		t.Fatalf("sessions = %v", e.State.Sessions)
	}
}

// With external_writes blocked, refinement questions and spec stay internal:
// nothing reaches the tracker or PR, everything is in State.Notes.
func TestInternalOnlyPolicy(t *testing.T) {
	origin := newOrigin(t)
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: start, type: tracker.transition, with: {to: in_progress}}
  - {id: ask, type: ask, with: {questions: ["Scope?"], post_to_tracker: true}}
  - {id: spec, type: task.update, with: {description: "## Spec", sync: description}}
  - {id: note, type: tracker.comment, with: {body: "hello"}}
  - {id: pr, type: vcs.open_pr}
  - {id: c, type: vcs.comment, with: {body: "AI review"}}
`
	fv := &fakeVCS{origin: origin}
	e, rep, tr := setup(t, wf, nil, fv, &fakeAgent{})
	e.Project.ExternalWrites = config.ExternalWrites{Mode: "internal"}
	e.State.Branch = "b1"
	rep.control.Decisions["ask#1"] = protocol.Decision{Approved: true, Answers: []string{"small"}}
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if len(tr.transitions)+len(tr.comments)+len(tr.updates) != 0 {
		t.Fatalf("tracker got writes: %+v", tr)
	}
	if fv.pr == nil {
		t.Fatal("PR must still be opened")
	}
	kinds := []string{}
	for _, n := range e.State.Notes {
		kinds = append(kinds, n.Step+":"+n.Kind)
	}
	want := "start:task_status|ask:task_comments|spec:task_fields|note:task_comments|c:pr_comments"
	if got := strings.Join(kinds, "|"); got != want {
		t.Fatalf("notes = %s, want %s", got, want)
	}
	if e.State.Spec != "## Spec" {
		t.Fatalf("spec not kept internally: %q", e.State.Spec)
	}
}

func TestInternalTaskNeverTouchesTracker(t *testing.T) {
	origin := newOrigin(t)
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: start, type: tracker.transition, with: {to: in_progress}}
  - {id: note, type: tracker.comment, with: {body: "hi"}}
`
	e, _, tr := setup(t, wf, nil, &fakeVCS{origin: origin}, &fakeAgent{})
	e.State.Task.Internal = true
	if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if len(tr.transitions)+len(tr.comments) != 0 || len(e.State.Notes) != 2 {
		t.Fatalf("tracker=%+v notes=%+v", tr, e.State.Notes)
	}
}

func TestExtractJSONWithNestedFences(t *testing.T) {
	out := "Summary text with `code`.\n\n```json\n{\n  \"ready\": true,\n  \"spec\": \"## Approach\\n```yaml\\nautopilot:\\n  enabled: true\\n```\\nmore {braces}\"\n}\n```\n"
	m, err := extractJSON(out)
	if err != nil {
		t.Fatal(err)
	}
	if m["ready"] != true || !strings.Contains(m["spec"].(string), "```yaml") {
		t.Fatalf("m = %v", m)
	}
	// prefers the last json block when the agent printed a draft first
	m, err = extractJSON("```json\n{\"ready\": false}\n```\nrevised:\n```json\n{\"ready\": true}\n```")
	if err != nil || m["ready"] != true {
		t.Fatalf("last block: %v %v", m, err)
	}
	// bare object without fences
	if m, err := extractJSON(`prefix {"a": {"b": 1}} suffix`); err != nil || m["a"] == nil {
		t.Fatalf("bare: %v %v", m, err)
	}
	if _, err := extractJSON("no json here"); err == nil {
		t.Fatal("expected error")
	}
}

func TestAgentJSONRepairTurn(t *testing.T) {
	origin := newOrigin(t)
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: refine, type: agent, with: {prompt: "refine", output: json, session_key: refine}}
`
	ag := &fakeAgent{}
	ag.act = func(dir, p string) string {
		if p == "refine" {
			return "```json\n{\"ready\": true, \"spec\": \"broken"
		}
		if !strings.Contains(p, "could not be parsed") {
			t.Errorf("unexpected prompt %q", p)
		}
		return `{"ready": true, "spec": "ok"}`
	}
	e, rep, _ := setup(t, wf, nil, &fakeVCS{origin: origin}, ag)
	if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if e.State.Steps["refine"]["spec"] != "ok" || len(ag.calls) != 2 || e.State.Sessions["refine"] != "s2" {
		t.Fatalf("steps=%v calls=%d sessions=%v", e.State.Steps["refine"], len(ag.calls), e.State.Sessions)
	}
}

type fakeFetcher struct{ fetched []string }

func (f *fakeFetcher) Fetch(_ context.Context, id string) (string, string, []byte, error) {
	f.fetched = append(f.fetched, id)
	if id == "att_gone" {
		return "", "", nil, fmt.Errorf("GET /api/worker/attachments/att_gone: 404 attachment not found")
	}
	return "image-1.png", "image/png", []byte("\x89PNG " + id), nil
}

func TestAgentPromptAttachments(t *testing.T) {
	origin := newOrigin(t)
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: refine, type: agent, with: {prompt: "refine {{.Task.Description}}"}}
  - {id: plain, type: agent, with: {prompt: "no images here"}}
`
	ag := &fakeAgent{act: func(dir, p string) string { return "ok" }}
	e, rep, _ := setup(t, wf, nil, &fakeVCS{origin: origin}, ag)
	e.State.Task.Description = "Bug: ![image-1.png](attachment:att_one) and again ![x](attachment:att_one)\n" +
		"<!-- drover:attachment:att_two --> ![y](attachment:att_gone)"
	ff := &fakeFetcher{}
	e.Attachments = ff
	if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if strings.Join(ff.fetched, ",") != "att_one,att_two,att_gone" {
		t.Fatalf("fetched = %v", ff.fetched)
	}
	p := ag.reqs[0].Prompt
	dir := e.Layout.Attachments("run1")
	for _, want := range []string{
		"refine Bug: ![image-1.png](attachment:att_one)", // original text intact
		"## Attached images",
		"- attachment:att_one → " + filepath.Join(dir, "att_one.png"),
		"- attachment:att_two → " + filepath.Join(dir, "att_two.png"),
		"- attachment:att_gone → (unavailable)",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q:\n%s", want, p)
		}
	}
	if strings.Count(p, "- attachment:att_one") != 1 {
		t.Errorf("duplicate ref listed twice:\n%s", p)
	}
	if len(ag.reqs[0].AddDirs) != 1 || ag.reqs[0].AddDirs[0] != dir {
		t.Errorf("AddDirs = %v", ag.reqs[0].AddDirs)
	}
	// Files live outside the checkout and never show in git status.
	if strings.HasPrefix(dir, e.State.Dir) {
		t.Errorf("attachments dir %s inside workspace %s", dir, e.State.Dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "att_one.png")); err != nil {
		t.Error(err)
	}
	out, _ := exec.Command("git", "-C", e.State.Dir, "status", "--porcelain").Output()
	if len(strings.TrimSpace(string(out))) != 0 {
		t.Errorf("git status not clean: %s", out)
	}
	if !strings.Contains(strings.Join(rep.events, "\n"), "warn could not download attachment att_gone") {
		t.Errorf("missing warn event:\n%s", strings.Join(rep.events, "\n"))
	}
	if ag.reqs[1].Prompt != "no images here" || ag.reqs[1].AddDirs != nil {
		t.Errorf("prompt without refs changed: %+v", ag.reqs[1])
	}
}

// A prompt that shows {{.PR.Body}} gets the description that is on the PR
// now (agents cannot read the PR themselves), and the body never lands in
// the persisted run state.
func TestAgentPromptReadsCurrentPRBody(t *testing.T) {
	origin := newOrigin(t)
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: review, type: agent, with: {prompt: "body=[{{.PR.Body}}]"}}
  - {id: plain, type: agent, with: {prompt: "no body"}}
`
	ag := &fakeAgent{act: func(dir, p string) string { return "ok" }}
	v := &fakeVCS{origin: origin, pr: &model.PullRequest{ID: "7", Number: 7, Branch: "feat", State: "open",
		Body: "## Component candidates\n- StatTile"}}
	e, rep, _ := setup(t, wf, nil, v, ag)
	e.State.PR = &model.PullRequest{ID: "7", Number: 7, Branch: "feat", State: "open"} // as persisted: no body
	if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if want := "body=[## Component candidates\n- StatTile]"; ag.reqs[0].Prompt != want {
		t.Fatalf("prompt = %q, want %q", ag.reqs[0].Prompt, want)
	}
	raw, err := json.Marshal(e.State)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "Component candidates") {
		t.Errorf("PR body persisted in run state: %s", raw)
	}

	// A failing read keeps the run going with a warning.
	v.getPRErr = func() error { return fmt.Errorf("dns down") }
	e2, rep2, _ := setup(t, wf, nil, v, &fakeAgent{act: func(dir, p string) string { return "ok" }})
	e2.State.PR = &model.PullRequest{ID: "7", Number: 7, Branch: "feat", State: "open"}
	if status, err := e2.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep2.events, "\n"))
	}
	if !strings.Contains(strings.Join(rep2.events, "\n"), "warn could not read the PR description") {
		t.Errorf("missing warn event:\n%s", strings.Join(rep2.events, "\n"))
	}
}

func TestIsStepFailure(t *testing.T) {
	for _, err := range []error{
		failf("CI failed: build"), failf("rejected: no"), failf("agent reported blocked: x"), failf("no review after 1h"),
		fmt.Errorf("wrapped: %w", failf("command failed: exit 1")),
		&StepError{StepID: "s", StepType: "ci.wait", Err: failf("CI failed")},
	} {
		if !IsStepFailure(err) {
			t.Errorf("IsStepFailure(%v) = false", err)
		}
	}
	for _, err := range []error{
		fmt.Errorf("loop limit: step x ran 3 times"), fmt.Errorf("template: bad"), nil,
		&StepError{StepID: "s", StepType: "agent", Err: fmt.Errorf("invalid JSON")},
	} {
		if IsStepFailure(err) {
			t.Errorf("IsStepFailure(%v) = true", err)
		}
	}
}

// TestExecuteFailureClassification: Execute returns a StepError carrying the
// failing step; expected failures (shell command, explicit fail) are step
// failures, template errors and loop limits are not.
func TestExecuteFailureClassification(t *testing.T) {
	cases := []struct {
		wf       string
		step     string
		stepType string
		expected bool
	}{
		{"steps:\n  - {id: test, type: shell, with: {run: \"exit 1\"}}\n", "test", "shell", true},
		{"steps:\n  - {id: jump, type: set, with: {vars: {a: b}}, next: fail}\n", "jump", "set", true},
		{"steps:\n  - {id: tpl, type: log, with: {message: \"{{.Nope.Missing}}\"}}\n", "tpl", "log", false},
	}
	for _, c := range cases {
		e, rep, _ := setup(t, "steps:\n  - {id: prepare, type: workspace.prepare}\n"+strings.TrimPrefix(c.wf, "steps:\n"), nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
		status, err := e.Execute(context.Background())
		if status != protocol.StatusFailed || err == nil {
			t.Fatalf("%s: status=%s err=%v\n%s", c.step, status, err, strings.Join(rep.events, "\n"))
		}
		var se *StepError
		if !errors.As(err, &se) || se.StepID != c.step || se.StepType != c.stepType {
			t.Errorf("%s: err = %#v", c.step, err)
		}
		if IsStepFailure(err) != c.expected {
			t.Errorf("%s: IsStepFailure = %v, want %v (%v)", c.step, !c.expected, c.expected, err)
		}
	}
}

// TestPrepareSetupFailureIsTaskFailure is a regression test: a project's setup
// command exiting non-zero is a failure of the project/host (FailureTask),
// not an internal error, and its last output line is visible.
func TestPrepareSetupFailureIsTaskFailure(t *testing.T) {
	cmd := `echo "installing"; echo "Node v20.0.0 != v22.23.1 (.nvmrc)"; exit 1`
	proj := "id: demo\ntracker: {type: none}\nrepos:\n  - {name: app, type: github, owner: o, repo: r, token: secret:T, setup: ['" + cmd + "']}\ngit: {author_name: Bot, author_email: bot@example.com}\n"
	e, rep, _ := setup(t, "steps:\n  - {id: prepare, type: workspace.prepare}\n", map[string]string{"project.yaml": proj}, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || err == nil {
		t.Fatalf("status=%s err=%v", status, err)
	}
	var se *StepError
	if !errors.As(err, &se) || se.StepID != "prepare" || se.StepType != "workspace.prepare" {
		t.Fatalf("err = %#v", err)
	}
	if !IsStepFailure(err) {
		t.Errorf("IsStepFailure = false: %v", err)
	}
	if want := fmt.Sprintf("setup %q: exit status 1: Node v20.0.0 != v22.23.1 (.nvmrc)", cmd); !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want it to contain %s", err, want)
	}
	if !strings.Contains(strings.Join(rep.events, "\n"), "[prepare] warn installing\nNode v20.0.0 != v22.23.1") {
		t.Errorf("missing warn event:\n%s", strings.Join(rep.events, "\n"))
	}
	if out, _ := e.State.Steps["prepare"]["output"].(string); !strings.Contains(out, "Node v20.0.0 != v22.23.1") {
		t.Errorf("output = %q", out)
	}
}

// TestPrepareCloneFailureIsInternal: git failures in prepare stay internal.
func TestPrepareCloneFailureIsInternal(t *testing.T) {
	e, _, _ := setup(t, "steps:\n  - {id: prepare, type: workspace.prepare}\n", nil, &fakeVCS{origin: filepath.Join(t.TempDir(), "missing")}, &fakeAgent{})
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || err == nil {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if IsStepFailure(err) {
		t.Errorf("IsStepFailure = true for clone failure: %v", err)
	}
}

func TestLastLineSuffix(t *testing.T) {
	for in, want := range map[string]string{
		"":                                   "",
		"\n  \n":                             "",
		"a\nlast line\n\n":                   ": last line",
		"boom\n[drover: timed out after 1m]": ": boom",
		strings.Repeat("x", 300):             ": " + strings.Repeat("x", 200) + "…",
	} {
		if got := lastLineSuffix(in, 200); got != want {
			t.Errorf("lastLineSuffix(%q) = %q, want %q", in, got, want)
		}
	}
}

const syncFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement", output: json}
  - {id: push, type: git.commit_push, with: {require_changes: true}}
  - {id: pr, type: vcs.open_pr, with: {body: "body"}}
  - id: checks
    type: vcs.wait_checks
    with: {interval: 10ms, timeout: 2s}
  - {id: sync, type: git.sync_base}
  - id: resolve_conflicts
    type: agent
    when: "{{.Steps.sync.conflicts}}"
    with: {prompt: "resolve {{.Steps.sync.files_md}}", session: continue, output: json}
    max_visits: 3
  - id: test_sync
    type: shell
    when: "{{.Steps.sync.updated}}"
    with: {run: "test -f feature.txt"}
  - id: push_sync
    type: git.commit_push
    when: "{{.Steps.sync.updated}}"
    with: {message: "Merge base"}
    on_failure: resolve_conflicts
    next: checks
  - {id: merge, type: vcs.merge, on_failure: sync, next: end}
`

// TestMergeConflictResolution: base moves with a conflicting change while
// the PR is open; merge fails with a conflict, sync_base merges main, the
// agent resolves (first leaving markers, which commit_push refuses), the
// merge commit is pushed and the PR merges.
func TestMergeConflictResolution(t *testing.T) {
	origin := newOrigin(t)
	fv := &fakeVCS{origin: origin}
	upstream := func() {
		c := filepath.Join(t.TempDir(), "c")
		git(t, filepath.Dir(c), "clone", "-q", origin, c)
		os.WriteFile(filepath.Join(c, "README.md"), []byte("hello upstream\n"), 0o644)
		git(t, c, "commit", "-qam", "upstream change")
		git(t, c, "push", "-q", "origin", "main")
	}
	merges := 0
	fv.beforeMerge = func() error {
		merges++
		if merges == 1 {
			upstream()
			return fmt.Errorf("PUT /pulls/1/merge: HTTP 405: Pull Request has merge conflicts")
		}
		return nil
	}
	resolves := 0
	ag := &fakeAgent{}
	ag.act = func(dir, prompt string) string {
		switch {
		case prompt == "implement":
			os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello feature\n"), 0o644)
			os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("ok\n"), 0o644)
			return "```json\n{\"summary\": \"x\"}\n```"
		case strings.HasPrefix(prompt, "resolve"):
			resolves++
			if !strings.Contains(prompt, "README.md") {
				t.Errorf("resolve prompt lacks files: %q", prompt)
			}
			if resolves == 1 { // stages the file with markers still in it
				exec.Command("git", "-C", dir, "add", "README.md").Run()
				return "```json\n{\"summary\": \"oops\"}\n```"
			}
			os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello upstream feature\n"), 0o644)
			exec.Command("git", "-C", dir, "add", "README.md").Run()
			return "```json\n{\"summary\": \"kept both\"}\n```"
		}
		t.Fatalf("unexpected prompt %q", prompt)
		return ""
	}
	e, rep, _ := setup(t, syncFlow, nil, fv, ag)
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if !fv.merged || resolves != 2 {
		t.Fatalf("merged=%v resolves=%d\n%s", fv.merged, resolves, strings.Join(rep.events, "\n"))
	}
	// the pushed branch contains main's commit and a clean README
	c := filepath.Join(t.TempDir(), "v")
	git(t, filepath.Dir(c), "clone", "-q", "-b", e.State.Branch, origin, c)
	b, _ := os.ReadFile(filepath.Join(c, "README.md"))
	if string(b) != "hello upstream feature\n" {
		t.Fatalf("README = %q", b)
	}
	git(t, c, "merge-base", "--is-ancestor", "origin/main", "HEAD")
}

func TestQuestionItems(t *testing.T) {
	in := []any{
		"Plain?",
		map[string]any{"question": "Which DB?", "why": "schema", "options": []any{"pg", "mysql"}},
		map[string]any{"question": "Bare?"},
		map[string]any{"question": "Count?", "options": []any{1, 2.5, map[string]any{"a": 1}}},
	}
	got := questionItems(in)
	want := []AskQuestion{
		{Question: "Plain?"},
		{Question: "Which DB?", Why: "schema", Options: []string{"pg", "mysql"}},
		{Question: "Bare?"},
		{Question: "Count?", Options: []string{"1", "2.5", "map[a:1]"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("items = %#v", got)
	}
	var flat []string
	for _, q := range got {
		flat = append(flat, q.flat())
	}
	wantFlat := []string{"Plain?", "Which DB? — _schema_ (options: pg | mysql)", "Bare?", "Count? (options: 1 | 2.5 | map[a:1])"}
	if !reflect.DeepEqual(flat, wantFlat) {
		t.Fatalf("flat = %#v", flat)
	}
	if got := questionItems("  "); got != nil {
		t.Fatalf("blank string = %#v", got)
	}
	if got := questionItems([]string{"a"}); !reflect.DeepEqual(got, []AskQuestion{{Question: "a"}}) {
		t.Fatalf("[]string = %#v", got)
	}
}

func TestQuestionsMarkdown(t *testing.T) {
	got := questionsMarkdown([]AskQuestion{
		{Question: "Use **pg**?", Why: "line one\nline two", Options: []string{"A —\n  yes", "B"}},
		{Question: "Plain?"},
	})
	want := "1. Use **pg**?\\\n   _line one line two_\n   - A — yes\n   - B\n2. **Plain?**\n"
	if got != want {
		t.Fatalf("markdown =\n%q\nwant\n%q", got, want)
	}
}

func TestOnBlockedRouting(t *testing.T) {
	flow := `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement", output: json}
    on_blocked: blocked
  - {id: after, type: log, with: {message: "not reached"}, next: end}
  - id: blocked
    type: log
    when: '{{ne .Task.Origin "error_report"}}'
    with: {message: "blocked: {{.Steps.implement.reason}}"}
    next: fail
  - {id: closed, type: tracker.comment, with: {body: "not a bug: {{.Steps.implement.reason}}"}, next: end}
`
	for _, origin := range []string{"", model.OriginErrorReport} {
		ag := &fakeAgent{act: func(dir, prompt string) string {
			return "```json\n{\"blocked\": true, \"reason\": \"binary older than config\"}\n```"
		}}
		e, rep, tr := setup(t, flow, nil, &fakeVCS{origin: newOrigin(t)}, ag)
		e.State.Task.Origin = origin
		status, err := e.Execute(context.Background())
		if origin == "" {
			if status != protocol.StatusFailed || err == nil || !strings.Contains(err.Error(), "jumped to fail: agent reported blocked: binary older") {
				t.Fatalf("plain task: status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
			}
			continue
		}
		if status != protocol.StatusSucceeded || len(tr.comments) != 1 || !strings.Contains(tr.comments[0], "binary older than config") {
			t.Fatalf("error report: status=%s err=%v comments=%v\n%s", status, err, tr.comments, strings.Join(rep.events, "\n"))
		}
	}
}

// TestOnNoCodeRouting: an agent that finished without touching the repo
// jumps to on_no_code, but only when the checkout really matches the base
// and a reason is given; otherwise the run fails instead of passing empty.
func TestOnNoCodeRouting(t *testing.T) {
	flow := `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement", output: json}
    on_no_code: no_code
  - {id: push, type: git.commit_push, with: {require_changes: true}, next: end}
  - {id: no_code, type: tracker.comment, with: {body: "no code: {{.Steps.implement.reason}}"}, next: end}
`
	cases := []struct {
		name, out, wantErr string
		edit, commit       bool
	}{
		{name: "clean", out: `{"no_code": true, "reason": "opened child issues"}`},
		{name: "no reason", out: `{"no_code": true, "reason": ""}`, wantErr: "without a reason"},
		{name: "dirty", out: `{"no_code": true, "reason": "x"}`, edit: true, wantErr: "uncommitted changes"},
		{name: "committed", out: `{"no_code": true, "reason": "x"}`, edit: true, commit: true, wantErr: "1 commit(s) ahead of main"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ag := &fakeAgent{act: func(dir, prompt string) string {
				if c.edit {
					os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("x\n"), 0o644)
				}
				if c.commit {
					git(t, dir, "add", ".")
					git(t, dir, "commit", "-m", "feat")
				}
				return "```json\n" + c.out + "\n```"
			}}
			e, rep, tr := setup(t, flow, nil, &fakeVCS{origin: newOrigin(t)}, ag)
			status, err := e.Execute(context.Background())
			if c.wantErr == "" {
				if status != protocol.StatusSucceeded || err != nil || len(tr.comments) != 1 || tr.comments[0] != "no code: opened child issues" {
					t.Fatalf("status=%s err=%v comments=%v\n%s", status, err, tr.comments, strings.Join(rep.events, "\n"))
				}
				if _, ran := e.State.Steps["push"]; ran {
					t.Fatalf("push ran after no_code")
				}
				return
			}
			if status != protocol.StatusFailed || err == nil || !strings.Contains(err.Error(), c.wantErr) || len(tr.comments) != 0 {
				t.Fatalf("status=%s err=%v comments=%v\n%s", status, err, tr.comments, strings.Join(rep.events, "\n"))
			}
		})
	}
}

// TestApprovalSurvivesWorkerRestart: a run stopped while waiting at an
// approval resumes the same visit, so an approval given for that wait (key
// gate#1) is honored instead of asking again under gate#2.
func TestApprovalSurvivesWorkerRestart(t *testing.T) {
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: gate, type: approval, with: {message: "ship it?"}}
  - {id: after, type: set, with: {vars: {shipped: yes}}}
`
	e, rep, _ := setup(t, wf, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan string, 1)
	go func() {
		st, _ := e.Execute(ctx)
		done <- st
	}()
	for !strings.Contains(strings.Join(rep.snapshot(), "\n"), "waiting for approval") {
		time.Sleep(5 * time.Millisecond)
	}
	cancel() // worker stops
	if st := <-done; st != protocol.StatusCancelled {
		t.Fatalf("stop status = %s", st)
	}
	raw, _ := json.Marshal(e.State)
	st, err := LoadState(raw)
	if err != nil {
		t.Fatal(err)
	}
	e.State = st
	rep.mu.Lock()
	rep.control.Decisions["gate#1"] = protocol.Decision{Approved: true}
	rep.mu.Unlock()
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded || e.State.Vars["shipped"] != "yes" {
		t.Fatalf("resume: status=%s err=%v\n%s", status, err, strings.Join(rep.snapshot(), "\n"))
	}
	if v := e.State.Visits["gate"]; v != 1 {
		t.Fatalf("gate visits = %d, want 1", v)
	}
	if !strings.Contains(strings.Join(rep.snapshot(), "\n"), "(visit 1, resumed)") {
		t.Fatalf("no resumed event:\n%s", strings.Join(rep.snapshot(), "\n"))
	}
}

func (r *memReporter) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// The fix-ci prompts must render when wait_checks errored before listing
// checks, so .Steps.checks only has ok/error.
func TestFixCIPromptsRenderWithoutFailedList(t *testing.T) {
	paths, _ := filepath.Glob("../../examples/projects/*/prompts/fix-ci.md")
	data := map[string]any{
		"PR":    map[string]any{"URL": "https://example/pr/1"},
		"Task":  map[string]any{"Key": "T-1"},
		"Steps": map[string]any{"checks": normalize(map[string]any{"ok": false, "error": "GET /pulls/25: no such host"})},
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out, err := render("fix_ci.prompt", string(b), data)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if !strings.Contains(out, "Failed checks: (unknown)") || !strings.Contains(out, "no such host") {
			t.Errorf("%s rendered:\n%s", p, out)
		}
	}
	if len(paths) < 3 {
		t.Errorf("expected 3 fix-ci prompts, got %v", paths)
	}
}

const waitChecksFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement"}
  - {id: push, type: git.commit_push}
  - {id: pr, type: vcs.open_pr, with: {body: "body"}}
  - id: checks
    type: vcs.wait_checks
    with: {interval: 10ms, timeout: 300ms}
    on_failure: fix_ci
  - {id: done, type: log, with: {message: "ok"}, next: end}
  - id: fix_ci
    type: agent
    with: {prompt: "fix ci {{join \", \" .Steps.checks.failed}}"}
`

func waitChecksAgent(t *testing.T, fixCI *int) *fakeAgent {
	ag := &fakeAgent{}
	ag.act = func(dir, prompt string) string {
		if strings.HasPrefix(prompt, "fix ci") {
			*fixCI++
			return "x"
		}
		os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("ok\n"), 0o644)
		return "done"
	}
	return ag
}

// A transient GetPR error (DNS) during wait_checks is retried instead of
// routing to on_failure.
func TestWaitChecksRetriesRefreshErrors(t *testing.T) {
	fails := 0
	fv := &fakeVCS{origin: newOrigin(t)}
	fv.getPRErr = func() error {
		if fails < 3 {
			fails++
			return fmt.Errorf("dial tcp: lookup api.github.com: no such host")
		}
		return nil
	}
	fixCI := 0
	e, rep, _ := setup(t, waitChecksFlow, nil, fv, waitChecksAgent(t, &fixCI))
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if fixCI != 0 {
		t.Errorf("fix_ci ran %d times", fixCI)
	}
	warns := 0
	for _, ev := range rep.events {
		if strings.Contains(ev, "[checks] warn checks: refresh PR:") {
			warns++
		}
	}
	if warns != 3 {
		t.Errorf("want 3 refresh warnings, got %d\n%s", warns, strings.Join(rep.events, "\n"))
	}
}

// A GetPR that never recovers fails after the timeout, citing the last error,
// and fix_ci still renders its prompt without a failed-checks list.
func TestWaitChecksRefreshErrorTimesOut(t *testing.T) {
	fv := &fakeVCS{origin: newOrigin(t)}
	fv.getPRErr = func() error { return fmt.Errorf("dial tcp: lookup api.github.com: no such host") }
	fixCI := 0
	e, rep, _ := setup(t, waitChecksFlow, nil, fv, waitChecksAgent(t, &fixCI))
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if fixCI != 1 {
		t.Fatalf("fix_ci ran %d times\n%s", fixCI, strings.Join(rep.events, "\n"))
	}
	msg, _ := e.State.Steps["checks"]["error"].(string)
	if !strings.Contains(msg, "CI still pending after") || !strings.Contains(msg, "no such host") {
		t.Errorf("checks error = %q", msg)
	}
}

func TestJoinAndTransient(t *testing.T) {
	if joinAny(", ", nil) != "" || joinAny(", ", []any{"a", 1}) != "a, 1" || joinAny("/", []string{"x", "y"}) != "x/y" {
		t.Fatal("joinAny")
	}
	out, err := render("t", `CI: {{join ", " .Steps.checks.failed}}.`, map[string]any{"Steps": map[string]map[string]any{"checks": {"ok": false}}})
	if err != nil || out != "CI: ." {
		t.Fatalf("render missing list: %q %v", out, err)
	}
	for _, m := range []string{`Get "https://api.github.com/x": dial tcp: lookup api.github.com: no such host`, "HTTP 503: unavailable"} {
		if !isTransient(fmt.Errorf("%s", m)) {
			t.Errorf("not transient: %s", m)
		}
	}
	if isTransient(failf("CI failed: no such host")) || isTransient(fmt.Errorf("HTTP 405: merge conflict")) {
		t.Error("step failures / 4xx must not be transient")
	}
}

// TestTransientErrorRetried: a network error is retried in place instead of
// routing to on_failure.
func TestTransientErrorRetried(t *testing.T) {
	old := retryBackoff
	retryBackoff = time.Millisecond
	defer func() { retryBackoff = old }()
	fv := &fakeVCS{origin: newOrigin(t)}
	calls := 0
	fv.beforeMerge = func() error {
		calls++
		if calls < 3 {
			return fmt.Errorf("dial tcp: lookup api.github.com: no such host")
		}
		return nil
	}
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: pr, type: vcs.open_pr, with: {body: b}}
  - {id: merge, type: vcs.merge, with: {require_checks: false}, on_failure: broken}
  - {id: ok, type: set, with: {vars: {r: ok}}, next: end}
  - {id: broken, type: set, with: {vars: {r: broken}}}
`
	ag := &fakeAgent{act: func(dir, p string) string { return "" }}
	e, rep, _ := setup(t, wf, nil, fv, ag)
	status, err := e.Execute(context.Background())
	if status != protocol.StatusSucceeded || e.State.Vars["r"] != "ok" || calls != 3 {
		t.Fatalf("status=%s err=%v r=%v calls=%d\n%s", status, err, e.State.Vars["r"], calls, strings.Join(rep.snapshot(), "\n"))
	}
}

// A resumed ask step must not comment the same questions again (it once
// posted one comment per worker restart).
func TestAskPostsQuestionsOnce(t *testing.T) {
	wf := `
steps:
  - {id: prepare, type: workspace.prepare}
  - {id: ask, type: ask, with: {questions: ["which theme?"], post_to_tracker: true}}
`
	e, rep, tr := setup(t, wf, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	for restart := 0; restart < 3; restart++ {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan string, 1)
		go func() {
			st, _ := e.Execute(ctx)
			done <- st
		}()
		want := restart + 1
		for strings.Count(strings.Join(rep.snapshot(), "\n"), "waiting for answers") < want {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		<-done
		raw, _ := json.Marshal(e.State)
		st, err := LoadState(raw)
		if err != nil {
			t.Fatal(err)
		}
		e.State = st
	}
	if len(tr.comments) != 1 {
		t.Fatalf("comments = %d, want 1: %v", len(tr.comments), tr.comments)
	}
}
