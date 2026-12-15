package tracker

import (
	"context"
	"fmt"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

type Tracker interface {
	ListReady(ctx context.Context) ([]model.Task, error)
	Get(ctx context.Context, key string) (model.Task, error)
	Transition(ctx context.Context, key, to string) error
	Comment(ctx context.Context, key, body string) error
	Create(ctx context.Context, d model.TaskDraft) (model.Task, error)
	Update(ctx context.Context, key string, u model.TaskUpdate) error
}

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

func MapTransition(cfg config.TrackerConfig, logical string) string {
	if v, ok := cfg.Transitions[logical]; ok {
		return v
	}
	return logical
}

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
