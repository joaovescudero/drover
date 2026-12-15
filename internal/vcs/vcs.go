package vcs

import (
	"context"
	"fmt"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

type Provider interface {
	CloneURL() string
	GitCredentials() (user, pass string)

	FindOpenPR(ctx context.Context, branch string) (*model.PullRequest, error) // nil, nil when none
	OpenPR(ctx context.Context, opts model.PROptions) (*model.PullRequest, error)
	GetPR(ctx context.Context, id string) (*model.PullRequest, error)

	Checks(ctx context.Context, pr *model.PullRequest) (model.CheckStatus, error)
	Reviews(ctx context.Context, pr *model.PullRequest) ([]model.Review, error)
	Comments(ctx context.Context, pr *model.PullRequest) ([]model.Comment, error)

	Comment(ctx context.Context, pr *model.PullRequest, body string) error
	Reply(ctx context.Context, pr *model.PullRequest, c model.Comment, body string, resolve bool) error
	Merge(ctx context.Context, pr *model.PullRequest, method string) error
	ClosePR(ctx context.Context, pr *model.PullRequest) error
	SetPRBase(ctx context.Context, pr *model.PullRequest, base string) error
}

func New(cfg config.RepoConfig, sec *secrets.Resolver) (Provider, error) {
	switch cfg.Type {
	case "github":
		return NewGitHub(cfg, sec)
	case "bitbucket":
		return NewBitbucket(cfg, sec)
	}
	return nil, fmt.Errorf("unknown vcs type %q", cfg.Type)
}
