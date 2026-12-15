// Package tracker abstracts issue trackers (Jira, GitHub Issues).
package tracker

import (
	"context"
	"fmt"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

// Tracker is an issue tracker scoped to one project.
type Tracker interface {
	// ListReady returns tasks matching the project's intake query.
	ListReady(ctx context.Context) ([]model.Task, error)
	// Get fetches a task by key (Jira "ACME-123", GitHub issue "42").
	Get(ctx context.Context, key string) (model.Task, error)
	// Transition moves a task to a status. `to` is already mapped through
	// tracker.transitions (logical -> real name).
	Transition(ctx context.Context, key, to string) error
	// Comment adds a comment (markdown/plain text) to the task.
	Comment(ctx context.Context, key, body string) error
	// Create opens a new task (ingest) using tracker.create defaults.
	Create(ctx context.Context, d model.TaskDraft) (model.Task, error)
	// Update changes title and/or description of a task.
	Update(ctx context.Context, key string, u model.TaskUpdate) error
}

// New builds the tracker for a project.
func New(cfg config.TrackerConfig, sec *secrets.Resolver) (Tracker, error) {
	switch cfg.Type {
	case "jira":
		return NewJira(cfg, sec)
	case "github_issues":
		return NewGitHubIssues(cfg, sec)
	case "none", "":
		return None{}, nil
	}
	return nil, fmt.Errorf("unknown tracker type %q", cfg.Type)
}

// MapTransition resolves a logical transition name through the config map.
func MapTransition(cfg config.TrackerConfig, logical string) string {
	if v, ok := cfg.Transitions[logical]; ok {
		return v
	}
	return logical
}

// None is a no-op tracker (manual runs only).
type None struct{}

func (None) ListReady(context.Context) ([]model.Task, error) { return nil, nil }
func (None) Get(_ context.Context, key string) (model.Task, error) {
	return model.Task{Key: key, Title: key}, nil
}
func (None) Transition(context.Context, string, string) error { return nil }
func (None) Comment(context.Context, string, string) error    { return nil }
func (None) Create(context.Context, model.TaskDraft) (model.Task, error) {
	return model.Task{}, fmt.Errorf("tracker type none cannot create tasks")
}
func (None) Update(context.Context, string, model.TaskUpdate) error { return nil }
