package vcs

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/httpapi"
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
	case config.RepoGitHub:
		return newGitHub(cfg, sec)
	case config.RepoBitbucket:
		return newBitbucket(cfg, sec)
	}
	return nil, fmt.Errorf("unknown vcs type %q", cfg.Type)
}

var (
	ErrMergeConflict  = errors.New("merge conflict")
	ErrHeadMoved      = errors.New("pull request head moved")
	ErrChecksExpected = errors.New("required check not reported")
	ErrNotResolved    = errors.New("reply posted, thread not resolved")
)

type kindError struct{ kind, err error }

func (e *kindError) Error() string   { return e.err.Error() }
func (e *kindError) Unwrap() []error { return []error{e.kind, e.err} }

func mergeError(err error) error {
	var ae *httpapi.APIError
	if !errors.As(err, &ae) {
		return err
	}
	m := strings.ToLower(ae.Body)
	switch {
	case strings.Contains(m, "conflict"):
		return &kindError{ErrMergeConflict, err}
	case strings.Contains(m, "head branch was modified"):
		return &kindError{ErrHeadMoved, err}
	case strings.Contains(m, "required status check") && strings.Contains(m, "is expected"):
		return &kindError{ErrChecksExpected, err}
	}
	return err
}

const (
	MergeSquash = "squash"
	MergeCommit = "merge"
	MergeRebase = "rebase"
)

func mergeMethod(host, method string) (string, error) {
	switch method {
	case "":
		return MergeSquash, nil
	case MergeSquash, MergeCommit, MergeRebase:
		return method, nil
	}
	return "", fmt.Errorf("%s: unknown merge method %q (%s|%s|%s)", host, method, MergeSquash, MergeCommit, MergeRebase)
}

func parsePRID(host, id string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "#"))
	if err != nil {
		return 0, fmt.Errorf("%s: invalid PR id %q", host, id)
	}
	return n, nil
}

func prNumber(host string, pr *model.PullRequest) (int, error) {
	if pr == nil {
		return 0, fmt.Errorf("%s: nil pull request", host)
	}
	if pr.Number > 0 {
		return pr.Number, nil
	}
	return parsePRID(host, pr.ID)
}

func notResolved(err error) error {
	return fmt.Errorf("%w: %w", ErrNotResolved, err)
}

func aggregateChecks(checks []model.Check) string {
	if len(checks) == 0 {
		return model.CheckNone
	}
	pending := false
	for _, c := range checks {
		if c.Failed() {
			return model.CheckFailure
		}
		if !c.Passed() {
			pending = true
		}
	}
	if pending {
		return model.CheckPending
	}
	return model.CheckSuccess
}
