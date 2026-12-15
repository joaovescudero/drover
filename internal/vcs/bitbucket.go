package vcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

const defaultBitbucketAPI = "https://api.bitbucket.org/2.0"

// Bitbucket implements Provider for Bitbucket Cloud (REST 2.0).
//
// Auth: an Atlassian API token with basic auth (username = Atlassian account
// email). When no username is configured the token is sent as a Bearer token,
// which is how workspace/repository access tokens authenticate.
type Bitbucket struct {
	workspace, slug string
	baseBranch      string
	webHost         string
	token           string
	gitUser         string
	api             *apiClient
}

var _ Provider = (*Bitbucket)(nil)

// NewBitbucket builds a Bitbucket Cloud provider. cfg.Owner is the workspace,
// cfg.Repo the repository slug; cfg.APIURL defaults to https://api.bitbucket.org/2.0.
func NewBitbucket(cfg config.RepoConfig, sec *secrets.Resolver) (*Bitbucket, error) {
	if cfg.Owner == "" || cfg.Repo == "" {
		return nil, fmt.Errorf("bitbucket repo %s: owner (workspace) and repo are required", cfg.Name)
	}
	if sec == nil {
		sec = secrets.NewStatic("", nil)
	}
	token, err := sec.Resolve(cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("bitbucket repo %s: token: %w", cfg.Name, err)
	}
	if token == "" {
		return nil, fmt.Errorf("bitbucket repo %s: token is empty", cfg.Name)
	}
	username, err := sec.Resolve(cfg.Username)
	if err != nil {
		return nil, fmt.Errorf("bitbucket repo %s: username: %w", cfg.Name, err)
	}
	gitUser, err := sec.Resolve(cfg.GitUser)
	if err != nil {
		return nil, fmt.Errorf("bitbucket repo %s: git_user: %w", cfg.Name, err)
	}
	if gitUser == "" {
		if username != "" {
			gitUser = "x-bitbucket-api-token-auth"
		} else {
			gitUser = "x-token-auth" // workspace/repository access token
		}
	}
	base := strings.TrimRight(cfg.APIURL, "/")
	if base == "" {
		base = defaultBitbucketAPI
	}
	bu, err := url.Parse(base)
	if err != nil || bu.Host == "" {
		return nil, fmt.Errorf("bitbucket repo %s: invalid api_url", cfg.Name)
	}
	webHost := bu.Host
	if h, ok := strings.CutPrefix(webHost, "api."); ok {
		webHost = h
	}
	baseBranch := cfg.BaseBranch
	if baseBranch == "" {
		baseBranch = "main"
	}
	b := &Bitbucket{
		workspace: cfg.Owner, slug: cfg.Repo, baseBranch: baseBranch,
		webHost: webHost, token: token, gitUser: gitUser,
	}
	b.api = newAPIClient(base, func(r *http.Request) {
		if username != "" {
			r.SetBasicAuth(username, token)
		} else {
			r.Header.Set("Authorization", "Bearer "+token)
		}
	})
	return b, nil
}

func (b *Bitbucket) CloneURL() string {
	return fmt.Sprintf("https://%s/%s/%s.git", b.webHost, b.workspace, b.slug)
}

func (b *Bitbucket) GitCredentials() (string, string) { return b.gitUser, b.token }

func (b *Bitbucket) repoPath(format string, a ...any) string {
	return fmt.Sprintf("/repositories/%s/%s", url.PathEscape(b.workspace), url.PathEscape(b.slug)) + fmt.Sprintf(format, a...)
}

// getPages follows Bitbucket's "next" links.
func bbPages[T any](ctx context.Context, c *apiClient, first string, maxPages int, each func([]T)) error {
	next := first
	for page := 0; next != "" && page < maxPages; page++ {
		var v struct {
			Values []T    `json:"values"`
			Next   string `json:"next"`
		}
		if _, err := c.do(ctx, http.MethodGet, next, nil, &v); err != nil {
			return err
		}
		each(v.Values)
		next = v.Next
	}
	return nil
}

// --- pull requests ---

type bbUser struct {
	DisplayName string `json:"display_name"`
	Nickname    string `json:"nickname"`
	UUID        string `json:"uuid"`
}

func (u *bbUser) name() string {
	if u == nil {
		return ""
	}
	if u.Nickname != "" {
		return u.Nickname
	}
	return u.DisplayName
}

type bbLinks struct {
	HTML struct {
		Href string `json:"href"`
	} `json:"html"`
}

type bbPR struct {
	ID          int     `json:"id"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	State       string  `json:"state"`
	Draft       bool    `json:"draft"`
	Links       bbLinks `json:"links"`
	Source      struct {
		Branch struct {
			Name string `json:"name"`
		} `json:"branch"`
		Commit struct {
			Hash string `json:"hash"`
		} `json:"commit"`
	} `json:"source"`
	Destination struct {
		Branch struct {
			Name string `json:"name"`
		} `json:"branch"`
	} `json:"destination"`
	Participants []struct {
		User           *bbUser   `json:"user"`
		Role           string    `json:"role"`
		Approved       bool      `json:"approved"`
		State          *string   `json:"state"`
		ParticipatedOn time.Time `json:"participated_on"`
	} `json:"participants"`
}

func (p *bbPR) toModel() *model.PullRequest {
	state := "open"
	switch p.State {
	case "MERGED":
		state = "merged"
	case "DECLINED", "SUPERSEDED":
		state = "closed"
	}
	return &model.PullRequest{
		ID: strconv.Itoa(p.ID), Number: p.ID, URL: p.Links.HTML.Href, Title: p.Title,
		Branch: p.Source.Branch.Name, Base: p.Destination.Branch.Name, State: state,
		HeadSHA: p.Source.Commit.Hash, Draft: p.Draft, Merged: p.State == "MERGED",
		Body: p.Description,
	}
}

func (b *Bitbucket) FindOpenPR(ctx context.Context, branch string) (*model.PullRequest, error) {
	q := url.Values{
		"state":   {"OPEN"},
		"q":       {fmt.Sprintf(`source.branch.name="%s"`, strings.ReplaceAll(branch, `"`, `\"`))},
		"pagelen": {"10"},
	}
	var resp struct {
		Values []bbPR `json:"values"`
	}
	if _, err := b.api.do(ctx, http.MethodGet, b.repoPath("/pullrequests?%s", q.Encode()), nil, &resp); err != nil {
		return nil, err
	}
	for i := range resp.Values {
		if resp.Values[i].Source.Branch.Name == branch {
			return resp.Values[i].toModel(), nil
		}
	}
	return nil, nil
}

func (b *Bitbucket) OpenPR(ctx context.Context, opts model.PROptions) (*model.PullRequest, error) {
	base := opts.Base
	if base == "" {
		base = b.baseBranch
	}
	in := map[string]any{
		"title":               opts.Title,
		"description":         opts.Body,
		"source":              map[string]any{"branch": map[string]string{"name": opts.Branch}},
		"destination":         map[string]any{"branch": map[string]string{"name": base}},
		"close_source_branch": true,
		"draft":               opts.Draft,
	}
	var pr bbPR
	if _, err := b.api.do(ctx, http.MethodPost, b.repoPath("/pullrequests"), in, &pr); err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusBadRequest {
			if existing, ferr := b.FindOpenPR(ctx, opts.Branch); ferr == nil && existing != nil {
				return existing, nil
			}
		}
		return nil, err
	}
	return pr.toModel(), nil
}

func (b *Bitbucket) getPR(ctx context.Context, id string) (*bbPR, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "#"))
	if err != nil {
		return nil, fmt.Errorf("bitbucket: invalid PR id %q", id)
	}
	var pr bbPR
	if _, err := b.api.do(ctx, http.MethodGet, b.repoPath("/pullrequests/%d", n), nil, &pr); err != nil {
		return nil, err
	}
	return &pr, nil
}

func (b *Bitbucket) GetPR(ctx context.Context, id string) (*model.PullRequest, error) {
	pr, err := b.getPR(ctx, id)
	if err != nil {
		return nil, err
	}
	return pr.toModel(), nil
}

func (b *Bitbucket) prID(pr *model.PullRequest) (int, error) {
	if pr == nil {
		return 0, fmt.Errorf("bitbucket: nil pull request")
	}
	if pr.Number > 0 {
		return pr.Number, nil
	}
	n, err := strconv.Atoi(pr.ID)
	if err != nil {
		return 0, fmt.Errorf("bitbucket: invalid PR id %q", pr.ID)
	}
	return n, nil
}

// --- checks ---

type bbStatus struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	State       string `json:"state"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

func (b *Bitbucket) Checks(ctx context.Context, pr *model.PullRequest) (model.CheckStatus, error) {
	id, err := b.prID(pr)
	if err != nil {
		return model.CheckStatus{}, err
	}
	sha := pr.HeadSHA
	if sha == "" {
		fresh, err := b.GetPR(ctx, strconv.Itoa(id))
		if err != nil {
			return model.CheckStatus{}, err
		}
		sha = fresh.HeadSHA
	}
	var checks []model.Check
	err = bbPages(ctx, b.api, b.repoPath("/commit/%s/statuses?pagelen=100", url.PathEscape(sha)), 20, func(vals []bbStatus) {
		for _, s := range vals {
			name := s.Name
			if name == "" {
				name = s.Key
			}
			c := model.Check{Name: name, URL: s.URL}
			switch s.State {
			case "INPROGRESS":
				c.Status = "in_progress"
			case "SUCCESSFUL":
				c.Status, c.Conclusion = "completed", "success"
			case "STOPPED":
				c.Status, c.Conclusion = "completed", "cancelled"
				c.Summary = truncate(s.Description, maxSummary)
			default: // FAILED and anything unknown
				c.Status, c.Conclusion = "completed", "failure"
				c.Summary = truncate(s.Description, maxSummary)
			}
			checks = append(checks, c)
		}
	})
	if err != nil {
		return model.CheckStatus{}, err
	}
	return model.CheckStatus{State: aggregateChecks(checks), Checks: checks}, nil
}

// --- reviews & comments ---

// Reviews derives reviews from PR participants (Bitbucket has no review objects).
func (b *Bitbucket) Reviews(ctx context.Context, pr *model.PullRequest) ([]model.Review, error) {
	id, err := b.prID(pr)
	if err != nil {
		return nil, err
	}
	raw, err := b.getPR(ctx, strconv.Itoa(id))
	if err != nil {
		return nil, err
	}
	var out []model.Review
	for _, p := range raw.Participants {
		state := ""
		switch {
		case p.Approved || (p.State != nil && *p.State == "approved"):
			state = "APPROVED"
		case p.State != nil && *p.State == "changes_requested":
			state = "CHANGES_REQUESTED"
		default:
			continue
		}
		r := model.Review{State: state, SubmittedAt: p.ParticipatedOn}
		if p.User != nil {
			r.ID, r.Author = p.User.UUID, p.User.name()
		}
		out = append(out, r)
	}
	return out, nil
}

type bbComment struct {
	ID      int `json:"id"`
	Content struct {
		Raw string `json:"raw"`
	} `json:"content"`
	User   *bbUser `json:"user"`
	Inline *struct {
		Path     string `json:"path"`
		From     *int   `json:"from"`
		To       *int   `json:"to"`
		Outdated bool   `json:"outdated"`
	} `json:"inline"`
	Parent *struct {
		ID int `json:"id"`
	} `json:"parent"`
	Deleted    bool            `json:"deleted"`
	Pending    bool            `json:"pending"`
	Resolution json.RawMessage `json:"resolution"`
	CreatedOn  time.Time       `json:"created_on"`
	Links      bbLinks         `json:"links"`
}

func (c *bbComment) resolved() bool {
	r := strings.TrimSpace(string(c.Resolution))
	return r != "" && r != "null"
}

func (b *Bitbucket) Comments(ctx context.Context, pr *model.PullRequest) ([]model.Comment, error) {
	id, err := b.prID(pr)
	if err != nil {
		return nil, err
	}
	var all []bbComment
	err = bbPages(ctx, b.api, b.repoPath("/pullrequests/%d/comments?pagelen=100", id), 50, func(vals []bbComment) {
		all = append(all, vals...)
	})
	if err != nil {
		return nil, err
	}
	byID := make(map[int]*bbComment, len(all))
	for i := range all {
		byID[all[i].ID] = &all[i]
	}
	root := func(c *bbComment) *bbComment {
		for depth := 0; c.Parent != nil && depth < 100; depth++ {
			p, ok := byID[c.Parent.ID]
			if !ok {
				break
			}
			c = p
		}
		return c
	}
	out := make([]model.Comment, 0, len(all))
	for i := range all {
		c := &all[i]
		if c.Deleted || c.Pending {
			continue
		}
		r := root(c)
		threadID := r.ID
		if c.Parent != nil && r == c { // parent not in listing: fall back to direct parent
			threadID = c.Parent.ID
		}
		m := model.Comment{
			ID: strconv.Itoa(c.ID), ThreadID: strconv.Itoa(threadID), Kind: model.CommentIssue,
			Author: c.User.name(), Body: c.Content.Raw, URL: c.Links.HTML.Href,
			CreatedAt: c.CreatedOn, Resolved: c.resolved() || r.resolved(),
		}
		inl := c.Inline
		if inl == nil {
			inl = r.Inline
		}
		if inl != nil {
			m.Kind, m.Path, m.Outdated = model.CommentInline, inl.Path, inl.Outdated
			if inl.To != nil {
				m.Line = *inl.To
			} else if inl.From != nil {
				m.Line = *inl.From
			}
		}
		out = append(out, m)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (b *Bitbucket) Comment(ctx context.Context, pr *model.PullRequest, body string) error {
	id, err := b.prID(pr)
	if err != nil {
		return err
	}
	in := map[string]any{"content": map[string]string{"raw": body}}
	_, err = b.api.do(ctx, http.MethodPost, b.repoPath("/pullrequests/%d/comments", id), in, nil)
	return err
}

// Reply posts a threaded reply; resolving is best-effort (on the thread root).
func (b *Bitbucket) Reply(ctx context.Context, pr *model.PullRequest, c model.Comment, body string, resolve bool) error {
	id, err := b.prID(pr)
	if err != nil {
		return err
	}
	parent, err := strconv.Atoi(c.ID)
	if err != nil {
		return fmt.Errorf("bitbucket: invalid comment id %q", c.ID)
	}
	in := map[string]any{"content": map[string]string{"raw": body}, "parent": map[string]int{"id": parent}}
	if _, err := b.api.do(ctx, http.MethodPost, b.repoPath("/pullrequests/%d/comments", id), in, nil); err != nil {
		return err
	}
	if resolve {
		target := c.ThreadID
		if target == "" {
			target = c.ID
		}
		if tid, err := strconv.Atoi(target); err == nil {
			_, _ = b.api.do(ctx, http.MethodPost, b.repoPath("/pullrequests/%d/comments/%d/resolve", id, tid), nil, nil)
		}
	}
	return nil
}

func (b *Bitbucket) Merge(ctx context.Context, pr *model.PullRequest, method string) error {
	id, err := b.prID(pr)
	if err != nil {
		return err
	}
	var strategy string
	switch method {
	case "", "squash":
		strategy = "squash"
	case "merge":
		strategy = "merge_commit"
	case "rebase":
		strategy = "fast_forward"
	default:
		return fmt.Errorf("bitbucket: unknown merge method %q (squash|merge|rebase)", method)
	}
	in := map[string]any{"merge_strategy": strategy, "close_source_branch": true}
	_, err = b.api.do(ctx, http.MethodPost, b.repoPath("/pullrequests/%d/merge", id), in, nil)
	return err
}

// SetPRBase changes the PR's destination branch (PUT; Bitbucket wants the
// title along with it).
func (b *Bitbucket) SetPRBase(ctx context.Context, pr *model.PullRequest, base string) error {
	id, err := b.prID(pr)
	if err != nil {
		return err
	}
	in := map[string]any{"title": pr.Title, "destination": map[string]any{"branch": map[string]any{"name": base}}}
	_, err = b.api.do(ctx, http.MethodPut, b.repoPath("/pullrequests/%d", id), in, nil)
	return err
}

// ClosePR declines the PR.
func (b *Bitbucket) ClosePR(ctx context.Context, pr *model.PullRequest) error {
	id, err := b.prID(pr)
	if err != nil {
		return err
	}
	_, err = b.api.do(ctx, http.MethodPost, b.repoPath("/pullrequests/%d/decline", id), nil, nil)
	return err
}
