package tracker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
)

func Guard(t Tracker, pol config.ExternalWrites, rec config.Recorder) Tracker {
	g := &guarded{Tracker: t, pol: pol, rec: rec}
	if r, ok := t.(Relations); ok {
		return &guardedRelations{guarded: g, Relations: r}
	}
	return g
}

type guarded struct {
	Tracker
	pol config.ExternalWrites
	rec config.Recorder
}

type guardedRelations struct {
	*guarded
	Relations
}

func (g *guarded) permit(kind, what, content string) bool {
	return g.pol.Permit(kind, what, content, g.rec)
}

func (g *guarded) Comment(ctx context.Context, key, body string) error {
	if !g.permit(config.WriteTaskComments, "comment on "+key, body) {
		return nil
	}
	return g.Tracker.Comment(ctx, key, body)
}

func (g *guarded) Update(ctx context.Context, key string, u model.TaskUpdate) error {
	var b strings.Builder
	if u.Title != nil {
		fmt.Fprintf(&b, "title: %s\n\n", *u.Title)
	}
	if u.Description != nil {
		b.WriteString(*u.Description)
	}
	if !g.permit(config.WriteTaskFields, "update of "+key, b.String()) {
		return nil
	}
	return g.Tracker.Update(ctx, key, u)
}

var ErrKeptInternal = errors.New("external_writes: task creation in the tracker is disabled for this project")

func (g *guarded) Create(ctx context.Context, d model.TaskDraft) (model.Task, error) {
	if !g.permit(config.WriteTaskCreate, "new task", d.Title) {
		return model.Task{}, ErrKeptInternal
	}
	if len(d.Labels) > 0 && !g.permit(config.WriteTaskLabels, "labels on new task", strings.Join(d.Labels, ", ")) {
		d.Labels = nil
	}
	return g.Tracker.Create(ctx, d)
}

type transitionPart struct{ kind, action string }

type transitionSplitter interface {
	splitTransition(to string) []transitionPart
}

func (g *guarded) Transition(ctx context.Context, key, to string) error {
	parts := []transitionPart{{config.WriteTaskStatus, to}}
	if s, ok := g.Tracker.(transitionSplitter); ok {
		parts = s.splitTransition(to)
	}
	var keep []string
	for _, p := range parts {
		if g.permit(p.kind, "transition of "+key, p.action) {
			keep = append(keep, p.action)
		}
	}
	if len(keep) == 0 {
		return nil
	}
	return g.Tracker.Transition(ctx, key, strings.Join(keep, ","))
}
