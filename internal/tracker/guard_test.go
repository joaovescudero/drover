package tracker

import (
	"context"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
)

type spyTracker struct {
	none
	calls []string
}

type ghSpy struct{ *spyTracker }

func (ghSpy) splitTransition(to string) []transitionPart {
	return (&GitHubIssues{}).splitTransition(to)
}

func (s *spyTracker) Transition(_ context.Context, k, to string) error {
	s.calls = append(s.calls, "transition "+to)
	return nil
}
func (s *spyTracker) Comment(_ context.Context, k, b string) error {
	s.calls = append(s.calls, "comment")
	return nil
}
func (s *spyTracker) Update(_ context.Context, k string, u model.TaskUpdate) error {
	s.calls = append(s.calls, "update")
	return nil
}
func (s *spyTracker) Create(_ context.Context, d model.TaskDraft) (model.Task, error) {
	s.calls = append(s.calls, "create labels="+strings.Join(d.Labels, ","))
	return model.Task{Key: "1"}, nil
}

func yes() *bool { b := true; return &b }
func no() *bool  { b := false; return &b }

func TestGuardPolicy(t *testing.T) {
	ctx := context.Background()
	var kept []string
	rec := func(kind, what, content string) { kept = append(kept, kind+":"+content) }

	spy := &spyTracker{}
	g := Guard(ghSpy{spy}, config.ExternalWrites{Mode: "internal", TaskStatus: yes()}, rec)
	g.Transition(ctx, "1", "label:in-progress,-label:ai-agent,close")
	g.Comment(ctx, "1", "questions")
	title := "T"
	g.Update(ctx, "1", model.TaskUpdate{Title: &title})
	if _, err := g.Create(ctx, model.TaskDraft{}); err == nil {
		t.Error("create should be refused when task_create is blocked")
	}
	if got := strings.Join(spy.calls, "|"); got != "transition close" {
		t.Errorf("sent = %s", got)
	}
	if got := strings.Join(kept, "|"); got != "task_labels:label:in-progress|task_labels:-label:ai-agent|task_comments:questions|task_fields:title: T\n\n|task_create:" {
		t.Errorf("kept = %q", got)
	}

	spy, kept = &spyTracker{}, nil
	g = Guard(spy, config.ExternalWrites{TaskLabels: no()}, rec)
	g.Transition(ctx, "H-1", "In Progress")
	g.Create(ctx, model.TaskDraft{Labels: []string{"ai-agent"}})
	if got := strings.Join(spy.calls, "|"); got != "transition In Progress|create labels=" {
		t.Errorf("sent = %s", got)
	}

	spy, kept = &spyTracker{}, nil
	g = Guard(spy, config.ExternalWrites{Mode: "internal"}, rec)
	g.Transition(ctx, "H-1", "Done")
	if len(spy.calls) != 0 || len(kept) != 1 {
		t.Errorf("sent=%v kept=%v", spy.calls, kept)
	}
}

func TestPolicySummary(t *testing.T) {
	s := config.ExternalWrites{Mode: "internal", PRComments: yes()}.Summary()
	if s[config.WritePRComments] != true || s[config.WriteTaskComments] != false || len(s) != 6 {
		t.Errorf("summary = %v", s)
	}
	if !(config.ExternalWrites{}).Allow(config.WriteTaskFields) {
		t.Error("default must allow")
	}
}

func TestGuardForwardsRelationsOnly(t *testing.T) {
	if _, ok := Guard(&spyTracker{}, config.ExternalWrites{}, nil).(Relations); ok {
		t.Error("a tracker without Relations must not gain it through Guard")
	}
	if _, ok := Guard(&Jira{}, config.ExternalWrites{}, nil).(Relations); !ok {
		t.Error("Guard must keep Relations")
	}
}

func TestInternalTracker(t *testing.T) {
	var kept []string
	tr := Internal(model.Task{Key: "IN-1", Title: "T"}, func(kind, what, content string) { kept = append(kept, kind) })
	if got, _ := tr.Get(context.Background(), "other"); got.Key != "IN-1" || got.Title != "T" {
		t.Errorf("get = %+v", got)
	}
	tr.Comment(context.Background(), "IN-1", "x")
	tr.Transition(context.Background(), "IN-1", "Done")
	if strings.Join(kept, ",") != "task_comments,task_status" {
		t.Errorf("kept = %v", kept)
	}
}
