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

func mergeMethod(method string) (string, error) {
	switch method {
	case "":
		return MergeSquash, nil
	case MergeSquash, MergeCommit, MergeRebase:
		return method, nil
	}
	return "", fmt.Errorf("unknown merge method %q (%s|%s|%s)", method, MergeSquash, MergeCommit, MergeRebase)
}

func parsePRID(id string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "#"))
	if err != nil {
		return 0, fmt.Errorf("invalid PR id %q", id)
	}
	return n, nil
}

func prNumber(pr *model.PullRequest) (int, error) {
	if pr == nil {
		return 0, errors.New("nil pull request")
	}
	if pr.Number > 0 {
		return pr.Number, nil
	}
	return parsePRID(pr.ID)
}

func headSHA(ctx context.Context, p Provider, pr *model.PullRequest) (string, error) {
	if pr != nil && pr.HeadSHA != "" {
		return pr.HeadSHA, nil
	}
	n, err := prNumber(pr)
	if err != nil {
		return "", err
	}
	fresh, err := p.GetPR(ctx, strconv.Itoa(n))
	if err != nil {
		return "", err
	}
	return fresh.HeadSHA, nil
}

func reuseOpenPR(ctx context.Context, p Provider, branch string, openErr error) (*model.PullRequest, error) {
	if existing, err := p.FindOpenPR(ctx, branch); err == nil && existing != nil {
		return existing, nil
	}
	return nil, openErr
}

func resolveCredentials(cfg config.RepoConfig, sec *secrets.Resolver) (token, gitUser string, err error) {
	token, err = sec.Resolve(cfg.Token)
	if err != nil {
		return "", "", fmt.Errorf("%s repo %s: token: %w", cfg.Type, cfg.Name, err)
	}
	if token == "" {
		return "", "", fmt.Errorf("%s repo %s: token is empty", cfg.Type, cfg.Name)
	}
	gitUser, err = sec.Resolve(cfg.GitUser)
	if err != nil {
		return "", "", fmt.Errorf("%s repo %s: git_user: %w", cfg.Type, cfg.Name, err)
	}
	return token, gitUser, nil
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
