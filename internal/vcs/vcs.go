// Package vcs abstracts code hosts (GitHub, Bitbucket Cloud).
//
// Everything works with a personal access token and polling: no GitHub App,
// OAuth app or webhook installation is required on the organization.
package vcs

import (
	"context"
	"fmt"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

// Provider is a code host scoped to a single repository.
type Provider interface {
	// CloneURL is the HTTPS clone URL without credentials.
	CloneURL() string
	// GitCredentials returns HTTPS basic-auth credentials for git (served via askpass).
	GitCredentials() (user, pass string)

	FindOpenPR(ctx context.Context, branch string) (*model.PullRequest, error) // nil, nil when none
	OpenPR(ctx context.Context, opts model.PROptions) (*model.PullRequest, error)
	GetPR(ctx context.Context, id string) (*model.PullRequest, error)

	// Checks returns aggregated CI state of the PR head commit.
	Checks(ctx context.Context, pr *model.PullRequest) (model.CheckStatus, error)
	Reviews(ctx context.Context, pr *model.PullRequest) ([]model.Review, error)
	// Comments returns every comment on the PR (inline, review bodies, conversation)
	// with Resolved/Outdated flags when the host exposes them.
	Comments(ctx context.Context, pr *model.PullRequest) ([]model.Comment, error)

	Comment(ctx context.Context, pr *model.PullRequest, body string) error
	// Reply answers a comment (in-thread when supported) and optionally resolves it.
	Reply(ctx context.Context, pr *model.PullRequest, c model.Comment, body string, resolve bool) error
	Merge(ctx context.Context, pr *model.PullRequest, method string) error
	// ClosePR closes the PR without merging (Bitbucket: decline).
	ClosePR(ctx context.Context, pr *model.PullRequest) error
	// SetPRBase changes the branch the PR merges into.
	SetPRBase(ctx context.Context, pr *model.PullRequest, base string) error
}

// New builds the provider for a repo config.
func New(cfg config.RepoConfig, sec *secrets.Resolver) (Provider, error) {
	switch cfg.Type {
	case "github":
		return NewGitHub(cfg, sec)
	case "bitbucket":
		return NewBitbucket(cfg, sec)
	}
	return nil, fmt.Errorf("unknown vcs type %q", cfg.Type)
}
