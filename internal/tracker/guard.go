package tracker

import (
	"context"
	"fmt"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
)

// Recorder receives writes that were kept internal instead of being sent.
type Recorder func(kind, what, content string)

// Guard enforces a project's external_writes policy on a tracker. Blocked
// writes are not sent; they are handed to rec so they stay visible inside
// drover. Reads are never affected.
func Guard(t Tracker, cfg config.TrackerConfig, pol config.ExternalWrites, rec Recorder) Tracker {
	return &guarded{Tracker: t, cfg: cfg, pol: pol, rec: rec}
}

type guarded struct {
	Tracker
	cfg config.TrackerConfig
	pol config.ExternalWrites
	rec Recorder
}

func (g *guarded) record(kind, what, content string) {
	if g.rec != nil {
		g.rec(kind, what, content)
	}
}

func (g *guarded) Comment(ctx context.Context, key, body string) error {
	if !g.pol.Allow(config.WriteTaskComments) {
		g.record(config.WriteTaskComments, "comment on "+key, body)
		return nil
	}
	return g.Tracker.Comment(ctx, key, body)
}

func (g *guarded) Update(ctx context.Context, key string, u model.TaskUpdate) error {
	if !g.pol.Allow(config.WriteTaskFields) {
		var b strings.Builder
		if u.Title != nil {
			fmt.Fprintf(&b, "title: %s\n\n", *u.Title)
		}
		if u.Description != nil {
			b.WriteString(*u.Description)
		}
		g.record(config.WriteTaskFields, "update of "+key, b.String())
		return nil
	}
	return g.Tracker.Update(ctx, key, u)
}

func (g *guarded) Create(ctx context.Context, d model.TaskDraft) (model.Task, error) {
	if !g.pol.Allow(config.WriteTaskCreate) {
		return model.Task{}, fmt.Errorf("external_writes: task creation in the tracker is disabled for this project")
	}
	if !g.pol.Allow(config.WriteTaskLabels) && len(d.Labels) > 0 {
		g.record(config.WriteTaskLabels, "labels on new task", strings.Join(d.Labels, ", "))
		d.Labels = nil
	}
	return g.Tracker.Create(ctx, d)
}

// Transition splits GitHub action lists into label and status actions so
// each part follows its own policy. Jira transitions are status changes.
func (g *guarded) Transition(ctx context.Context, key, to string) error {
	if g.cfg.Type != "github_issues" {
		if !g.pol.Allow(config.WriteTaskStatus) {
			g.record(config.WriteTaskStatus, "transition of "+key, to)
			return nil
		}
		return g.Tracker.Transition(ctx, key, to)
	}
	var keep []string
	for _, a := range strings.Split(to, ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		kind := config.WriteTaskStatus
		if l := strings.ToLower(a); strings.HasPrefix(l, "label:") || strings.HasPrefix(l, "-label:") {
			kind = config.WriteTaskLabels
		}
		if !g.pol.Allow(kind) {
			g.record(kind, "transition of "+key, a)
			continue
		}
		keep = append(keep, a)
	}
	if len(keep) == 0 {
		return nil
	}
	return g.Tracker.Transition(ctx, key, strings.Join(keep, ","))
}

// Internal is the tracker used for tasks that exist only inside
// drover: reads return the stored task, writes are recorded.
func Internal(t model.Task, rec Recorder) Tracker {
	return Guard(internalTracker{task: t}, config.TrackerConfig{Type: "internal"}, config.ExternalWrites{Mode: "internal"}, rec)
}

type internalTracker struct{ task model.Task }

func (i internalTracker) ListReady(context.Context) ([]model.Task, error) { return nil, nil }
func (i internalTracker) Get(context.Context, string) (model.Task, error) { return i.task, nil }
func (internalTracker) Transition(context.Context, string, string) error  { return nil }
func (internalTracker) Comment(context.Context, string, string) error     { return nil }
func (internalTracker) Create(context.Context, model.TaskDraft) (model.Task, error) {
	return model.Task{}, fmt.Errorf("internal tracker cannot create tasks")
}
func (internalTracker) Update(context.Context, string, model.TaskUpdate) error { return nil }
