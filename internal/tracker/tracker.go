package tracker

import (
	"context"
	"fmt"
	"strings"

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

type Relations interface {
	Children(ctx context.Context, parentKey string) (model.Task, []model.Child, error)
}

func New(cfg config.TrackerConfig, sec *secrets.Resolver) (Tracker, error) {
	switch cfg.Type {
	case config.TrackerJira:
		return newJira(cfg, sec)
	case config.TrackerGitHubIssues:
		return newGitHubIssues(cfg, sec)
	case config.TrackerNone:
		return none{}, nil
	}
	return nil, fmt.Errorf("unknown tracker type %q", cfg.Type)
}

func MapTransition(cfg config.TrackerConfig, logical string) string {
	if v, ok := cfg.Transitions[logical]; ok {
		return v
	}
	return logical
}

func Internal(t model.Task, rec config.Recorder) Tracker {
	return Guard(none{task: &t}, config.ExternalWrites{Mode: config.WriteModeInternal}, rec)
}

type none struct{ task *model.Task }

func (none) ListReady(context.Context) ([]model.Task, error) { return nil, nil }
func (n none) Get(_ context.Context, key string) (model.Task, error) {
	if n.task != nil {
		return *n.task, nil
	}
	return model.Task{Key: key, Title: key}, nil
}
func (none) Transition(context.Context, string, string) error { return nil }
func (none) Comment(context.Context, string, string) error    { return nil }
func (none) Create(context.Context, model.TaskDraft) (model.Task, error) {
	return model.Task{}, fmt.Errorf("tracker type none cannot create tasks")
}
func (none) Update(context.Context, string, model.TaskUpdate) error { return nil }

const (
	pageSize    = 50
	maxIssues   = 200
	maxComments = 10
	maxPages    = 10
)

func comment(author, created, body string) string {
	h := "**" + author + "**"
	if created != "" {
		h += " (" + created + ")"
	}
	return h + ":\n" + body
}

func withComments(desc string, comments []string) string {
	if len(comments) == 0 {
		return desc
	}
	return strings.TrimSpace(desc + "\n\n## Comments\n\n" + strings.Join(comments, "\n\n"))
}
