package worker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/vcs"
)

type fakeTracker struct {
	comments    []string
	transitions []string
	err         error
	commentErr  error
	transErr    error
	commentN    int
	transN      int
	createN     int
}

func (f *fakeTracker) ListReady(context.Context) ([]model.Task, error) { return nil, nil }
func (f *fakeTracker) Get(_ context.Context, k string) (model.Task, error) {
	return model.Task{Key: k}, nil
}
func (f *fakeTracker) Transition(_ context.Context, k, to string) error {
	f.transN++
	if f.err != nil {
		return f.err
	}
	if f.transErr != nil {
		return f.transErr
	}
	f.transitions = append(f.transitions, k+"="+to)
	return nil
}
func (f *fakeTracker) Comment(_ context.Context, k, body string) error {
	f.commentN++
	if f.err != nil {
		return f.err
	}
	if f.commentErr != nil {
		return f.commentErr
	}
	f.comments = append(f.comments, k+": "+body)
	return nil
}
func (f *fakeTracker) Create(_ context.Context, d model.TaskDraft) (model.Task, error) {
	f.createN++
	return model.Task{Key: "T-1", Title: d.Title}, nil
}
func (f *fakeTracker) Update(context.Context, string, model.TaskUpdate) error { return nil }

type fakePR struct {
	vcs.Provider
	state      string
	merged     bool
	gotID      string
	comments   []string
	closed     bool
	closeErr   error
	commentErr error
	closeN     int
}

func (f *fakePR) GetPR(_ context.Context, id string) (*model.PullRequest, error) {
	f.gotID = id
	return &model.PullRequest{ID: id, URL: "https://github.com/o/r/pull/" + id, State: f.state, Merged: f.merged}, nil
}
func (f *fakePR) Comment(_ context.Context, _ *model.PullRequest, body string) error {
	if f.commentErr != nil {
		return f.commentErr
	}
	f.comments = append(f.comments, body)
	return nil
}
func (f *fakePR) ClosePR(context.Context, *model.PullRequest) error {
	f.closeN++
	if f.closeErr != nil {
		return f.closeErr
	}
	f.closed = true
	return nil
}

type closeCase struct {
	tr     *fakeTracker
	pr     *fakePR
	notes  []string
	events []string
	c      *closer
}

func newCloseCase(pol config.ExternalWrites, transitions map[string]string, closePR bool) *closeCase {
	cc := &closeCase{tr: &fakeTracker{}, pr: &fakePR{state: "open"}}
	proj := &config.Project{ID: "p", ExternalWrites: pol,
		Tracker: config.TrackerConfig{Type: "github_issues", Owner: "o", Repo: "r", Transitions: transitions},
		Repos:   []config.RepoConfig{{Name: "app", Type: "github"}}}
	run := &protocol.Run{ID: "r1", Project: "p", TaskKey: "42", TaskURL: "https://github.com/o/r/issues/42", Repo: "app", Status: model.StatusFailed, CurrentStep: "fix_ci",
		Message: "CI red: token sk-SECRET leaked", PRURL: "https://github.com/o/r/pull/12", CloseComment: "obsolete",
		State: []byte(`{"task":{"key":"42"},"pr":{"id":"12","number":12}}`)}
	cc.c = &closer{job: protocol.CloseJob{Run: run, ClosePR: closePR}, project: proj, tracker: cc.tr,
		newVCS: func(config.RepoConfig) (vcs.Provider, error) { return cc.pr, nil },
		rec:    func(kind, what, content string) { cc.notes = append(cc.notes, kind+"|"+what+"|"+content) },
		redact: func(s string) string { return strings.ReplaceAll(s, "sk-SECRET", "***") },
		event:  func(kind, msg string) { cc.events = append(cc.events, kind+": "+msg) }}
	cc.c.tracker = tracker.Guard(cc.tr, pol, cc.c.record)
	return cc
}

func TestCloserAllAllowed(t *testing.T) {
	cc := newCloseCase(config.ExternalWrites{}, map[string]string{"closed": "close,-label:in-progress"}, true)
	if err := cc.c.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cc.tr.comments) != 1 {
		t.Fatalf("comments = %v", cc.tr.comments)
	}
	body := cc.tr.comments[0]
	for _, want := range []string{"drover run r1 failed at fix_ci and was closed by the operator.", "Reason: obsolete", "Error: CI red: token *** leaked", "PR: https://github.com/o/r/pull/12"} {
		if !strings.Contains(body, want) {
			t.Errorf("comment misses %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "sk-SECRET") {
		t.Error("secret in comment")
	}
	if len(cc.tr.transitions) != 1 || cc.tr.transitions[0] != "42=close,-label:in-progress" {
		t.Fatalf("transitions = %v", cc.tr.transitions)
	}
	if cc.pr.gotID != "12" || len(cc.pr.comments) != 1 || !cc.pr.closed || strings.Contains(cc.pr.comments[0], "sk-SECRET") {
		t.Fatalf("pr = %+v", cc.pr)
	}
	if len(cc.notes) != 0 {
		t.Fatalf("notes = %v", cc.notes)
	}
}

func TestCloserBlockedWritesBecomeNotes(t *testing.T) {
	cc := newCloseCase(config.ExternalWrites{Mode: "internal"}, map[string]string{"closed": "close"}, true)
	if err := cc.c.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cc.tr.comments) != 0 || len(cc.tr.transitions) != 0 || len(cc.pr.comments) != 0 {
		t.Fatalf("external writes: %v %v %v", cc.tr.comments, cc.tr.transitions, cc.pr.comments)
	}
	if len(cc.notes) != 3 || !strings.HasPrefix(cc.notes[0], config.WriteTaskComments+"|") ||
		!strings.HasPrefix(cc.notes[1], config.WriteTaskStatus+"|") || !strings.HasPrefix(cc.notes[2], config.WritePRComments+"|") {
		t.Fatalf("notes = %v", cc.notes)
	}
	if !cc.pr.closed {
		t.Fatal("PR not closed")
	}
	for _, ev := range cc.events {
		if strings.Contains(ev, "commented on") || strings.Contains(ev, "transition closed (") {
			t.Fatalf("kept-internal write reported as done: %v", cc.events)
		}
	}
}

func TestCloserNoClosedTransition(t *testing.T) {
	cc := newCloseCase(config.ExternalWrites{}, nil, true)
	if err := cc.c.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cc.tr.comments) != 1 || len(cc.tr.transitions) != 0 {
		t.Fatalf("comments=%v transitions=%v", cc.tr.comments, cc.tr.transitions)
	}
}

func TestCloserLeavesPRAlone(t *testing.T) {
	for name, set := range map[string]func(*closeCase){
		"keep":   func(cc *closeCase) { cc.c.job.ClosePR = false },
		"closed": func(cc *closeCase) { cc.pr.state = "closed" },
		"merged": func(cc *closeCase) { cc.pr.state, cc.pr.merged = "merged", true },
		"no PR":  func(cc *closeCase) { cc.c.job.Run.PRURL = "" },
		"norepo": func(cc *closeCase) { cc.c.job.Run.Repo = "" },
	} {
		cc := newCloseCase(config.ExternalWrites{}, nil, true)
		set(cc)
		if err := cc.c.run(context.Background()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cc.pr.closed || len(cc.pr.comments) != 0 {
			t.Fatalf("%s: PR touched: %+v", name, cc.pr)
		}
	}
}

func TestCloserAPIErrors(t *testing.T) {
	cc := newCloseCase(config.ExternalWrites{}, map[string]string{"closed": "close"}, true)
	cc.tr.err = errors.New("tracker 500 sk-SECRET")
	cc.pr.closeErr = errors.New("github 403")
	err := cc.c.run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "tracker 500") || !strings.Contains(err.Error(), "github 403") {
		t.Fatalf("err = %v", err)
	}
	for _, ev := range cc.events {
		if strings.Contains(ev, "sk-SECRET") {
			t.Fatalf("secret in event %q", ev)
		}
	}
}

func TestCloserTaskFromAnotherTracker(t *testing.T) {
	cc := newCloseCase(config.ExternalWrites{}, map[string]string{"closed": "close"}, true)
	cc.c.project.Tracker.Repo = "r-new"
	if err := cc.c.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cc.tr.commentN != 0 || cc.tr.transN != 0 {
		t.Fatalf("tracker touched: comments=%d transitions=%d", cc.tr.commentN, cc.tr.transN)
	}
	if !slices.ContainsFunc(cc.events, func(e string) bool {
		return strings.HasPrefix(e, protocol.EventWarn+": ") && strings.Contains(e, "https://github.com/o/r/issues/42")
	}) {
		t.Fatalf("events = %v", cc.events)
	}
	if !cc.pr.closed {
		t.Fatal("PR not closed")
	}
}

func TestCloserInternalTask(t *testing.T) {
	cc := newCloseCase(config.ExternalWrites{}, map[string]string{"closed": "close"}, true)
	cc.c.job.Run.TaskKey = "IN-ABC123"
	if err := cc.c.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cc.tr.comments) != 0 || len(cc.tr.transitions) != 0 || !cc.pr.closed {
		t.Fatalf("internal task: %v %v %v", cc.tr.comments, cc.tr.transitions, cc.pr.closed)
	}
}

func TestCloserRetrySkipsDoneSteps(t *testing.T) {
	trans := map[string]string{"closed": "close"}
	cc := newCloseCase(config.ExternalWrites{}, trans, true)
	cc.pr.closeErr = errors.New("github 502")
	if err := cc.c.run(context.Background()); err == nil {
		t.Fatal("want error")
	}
	done := cc.c.doneList()
	if got := strings.Join(done, ","); got != "task_comment,transition,pr_comment" {
		t.Fatalf("done = %q", got)
	}

	cc2 := newCloseCase(config.ExternalWrites{}, trans, true)
	cc2.c.job.Done = done
	if err := cc2.c.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cc2.tr.commentN != 0 || cc2.tr.transN != 0 || len(cc2.pr.comments) != 0 {
		t.Fatalf("repeated steps: comments=%d transitions=%d pr comments=%v", cc2.tr.commentN, cc2.tr.transN, cc2.pr.comments)
	}
	if cc2.pr.closeN != 1 || !cc2.pr.closed {
		t.Fatalf("ClosePR calls = %d", cc2.pr.closeN)
	}
	if got := strings.Join(cc2.c.doneList(), ","); got != "task_comment,transition,pr_comment,pr_closed" {
		t.Fatalf("done after retry = %q", got)
	}
}

func TestCloserRetryCommentOnly(t *testing.T) {
	trans := map[string]string{"closed": "close"}
	cc := newCloseCase(config.ExternalWrites{}, trans, false)
	cc.tr.commentErr = errors.New("tracker 500")
	if err := cc.c.run(context.Background()); err == nil {
		t.Fatal("want error")
	}
	done := cc.c.doneList()
	if got := strings.Join(done, ","); got != "transition" {
		t.Fatalf("done = %q", got)
	}
	cc2 := newCloseCase(config.ExternalWrites{}, trans, false)
	cc2.c.job.Done = done
	if err := cc2.c.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(cc2.tr.comments) != 1 || cc2.tr.transN != 0 {
		t.Fatalf("comments=%v transitions=%d", cc2.tr.comments, cc2.tr.transN)
	}
}

func TestCloserRetryPRClosedMeanwhile(t *testing.T) {
	cc := newCloseCase(config.ExternalWrites{}, nil, true)
	cc.c.job.Done = []string{protocol.CloseStepTaskComment, protocol.CloseStepPRComment}
	cc.pr.state = "closed"
	if err := cc.c.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if cc.tr.commentN != 0 || len(cc.pr.comments) != 0 || cc.pr.closeN != 0 {
		t.Fatalf("touched: %d %v %d", cc.tr.commentN, cc.pr.comments, cc.pr.closeN)
	}
	if got := strings.Join(cc.c.doneList(), ","); got != "task_comment,pr_comment,pr_closed" {
		t.Fatalf("done = %q", got)
	}
}

func TestCloserBlockedWritesCountAsDone(t *testing.T) {
	cc := newCloseCase(config.ExternalWrites{Mode: "internal"}, map[string]string{"closed": "close"}, true)
	cc.pr.closeErr = errors.New("github 502")
	cc.c.run(context.Background())
	if got := strings.Join(cc.c.doneList(), ","); got != "task_comment,transition,pr_comment" {
		t.Fatalf("done = %q", got)
	}
}
