package vcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

const (
	defaultGitHubAPI = "https://api.github.com"
	maxSummary       = 4 << 10
	maxLogTail       = 8 << 10
	logTailLines     = 150
	maxLogFetches    = 3 // per Checks call
)

// GitHub implements Provider for github.com and GitHub Enterprise Server
// using a personal access token (classic or fine-grained) and polling.
type GitHub struct {
	owner, repo string
	base        string
	baseBranch  string
	gqlURL      string
	webHost     string
	token       string
	gitUser     string
	api         *apiClient

	logMu    sync.Mutex
	logCache map[int64]string // job id -> log tail
}

var _ Provider = (*GitHub)(nil)

// NewGitHub builds a GitHub provider. cfg.APIURL defaults to https://api.github.com;
// for GHES use https://host/api/v3.
func NewGitHub(cfg config.RepoConfig, sec *secrets.Resolver) (*GitHub, error) {
	if cfg.Owner == "" || cfg.Repo == "" {
		return nil, fmt.Errorf("github repo %s: owner and repo are required", cfg.Name)
	}
	if sec == nil {
		sec = secrets.NewStatic("", nil)
	}
	token, err := sec.Resolve(cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("github repo %s: token: %w", cfg.Name, err)
	}
	if token == "" {
		return nil, fmt.Errorf("github repo %s: token is empty", cfg.Name)
	}
	gitUser, err := sec.Resolve(cfg.GitUser)
	if err != nil {
		return nil, fmt.Errorf("github repo %s: git_user: %w", cfg.Name, err)
	}
	if gitUser == "" {
		gitUser = "x-access-token"
	}
	base := strings.TrimRight(cfg.APIURL, "/")
	if base == "" {
		base = defaultGitHubAPI
	}
	bu, err := url.Parse(base)
	if err != nil || bu.Host == "" {
		return nil, fmt.Errorf("github repo %s: invalid api_url", cfg.Name)
	}
	gql := base + "/graphql"
	if strings.HasSuffix(bu.Path, "/api/v3") { // GHES: /api/v3 -> /api/graphql
		gql = strings.TrimSuffix(base, "/v3") + "/graphql"
	}
	webHost := bu.Host
	if h, ok := strings.CutPrefix(webHost, "api."); ok { // api.github.com, api.<sub>.ghe.com
		webHost = h
	}
	baseBranch := cfg.BaseBranch
	if baseBranch == "" {
		baseBranch = "main"
	}
	g := &GitHub{
		owner: cfg.Owner, repo: cfg.Repo, base: base, baseBranch: baseBranch,
		gqlURL: gql, webHost: webHost, token: token, gitUser: gitUser,
		logCache: map[int64]string{},
	}
	g.api = newAPIClient(base, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if r.Header.Get("Accept") == "application/json" {
			r.Header.Set("Accept", "application/vnd.github+json")
		}
	})
	return g, nil
}

func (g *GitHub) CloneURL() string {
	return fmt.Sprintf("https://%s/%s/%s.git", g.webHost, g.owner, g.repo)
}

func (g *GitHub) GitCredentials() (string, string) { return g.gitUser, g.token }

func (g *GitHub) repoPath(format string, a ...any) string {
	return fmt.Sprintf("/repos/%s/%s", url.PathEscape(g.owner), url.PathEscape(g.repo)) + fmt.Sprintf(format, a...)
}

// --- pull requests ---

type ghPR struct {
	Number   int     `json:"number"`
	HTMLURL  string  `json:"html_url"`
	Title    string  `json:"title"`
	Body     string  `json:"body"`
	State    string  `json:"state"`
	Draft    bool    `json:"draft"`
	Merged   bool    `json:"merged"`
	MergedAt *string `json:"merged_at"`
	// Only GET /pulls/{n} fills these; "dirty" = conflicts with the base.
	MergeableState string `json:"mergeable_state"`
	Head           struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (p *ghPR) toModel() *model.PullRequest {
	merged := p.Merged || p.MergedAt != nil
	state := "open"
	switch {
	case merged:
		state = "merged"
	case p.State == "closed":
		state = "closed"
	}
	return &model.PullRequest{
		ID: strconv.Itoa(p.Number), Number: p.Number, URL: p.HTMLURL, Title: p.Title,
		Branch: p.Head.Ref, Base: p.Base.Ref, State: state, HeadSHA: p.Head.SHA,
		Draft: p.Draft, Merged: merged, Conflicts: state == "open" && p.MergeableState == "dirty",
		Body: p.Body,
	}
}

func (g *GitHub) FindOpenPR(ctx context.Context, branch string) (*model.PullRequest, error) {
	q := url.Values{"head": {g.owner + ":" + branch}, "state": {"open"}, "per_page": {"10"}}
	var prs []ghPR
	if _, err := g.api.do(ctx, http.MethodGet, g.repoPath("/pulls?%s", q.Encode()), nil, &prs); err != nil {
		return nil, err
	}
	for i := range prs {
		if prs[i].Head.Ref == branch {
			return prs[i].toModel(), nil
		}
	}
	return nil, nil
}

func (g *GitHub) OpenPR(ctx context.Context, opts model.PROptions) (*model.PullRequest, error) {
	base := opts.Base
	if base == "" {
		base = g.baseBranch
	}
	in := map[string]any{"title": opts.Title, "body": opts.Body, "head": opts.Branch, "base": base, "draft": opts.Draft}
	var pr ghPR
	_, err := g.api.do(ctx, http.MethodPost, g.repoPath("/pulls"), in, &pr)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == http.StatusUnprocessableEntity && strings.Contains(strings.ToLower(ae.Body), "already exists") {
			existing, ferr := g.FindOpenPR(ctx, opts.Branch)
			if ferr == nil && existing != nil {
				return existing, nil
			}
		}
		return nil, err
	}
	return pr.toModel(), nil
}

func (g *GitHub) GetPR(ctx context.Context, id string) (*model.PullRequest, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "#"))
	if err != nil {
		return nil, fmt.Errorf("github: invalid PR id %q", id)
	}
	var pr ghPR
	if _, err := g.api.do(ctx, http.MethodGet, g.repoPath("/pulls/%d", n), nil, &pr); err != nil {
		return nil, err
	}
	return pr.toModel(), nil
}

func (g *GitHub) prNumber(pr *model.PullRequest) (int, error) {
	if pr == nil {
		return 0, fmt.Errorf("github: nil pull request")
	}
	if pr.Number > 0 {
		return pr.Number, nil
	}
	n, err := strconv.Atoi(pr.ID)
	if err != nil {
		return 0, fmt.Errorf("github: invalid PR id %q", pr.ID)
	}
	return n, nil
}

// --- pagination ---

var linkNextRe = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="next"`)

func nextLink(h http.Header) string {
	for _, l := range h.Values("Link") {
		if m := linkNextRe.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	return ""
}

// getAll follows Link rel="next" pages, calling each(page body decoder).
func getAll[T any](ctx context.Context, c *apiClient, first string, maxPages int, each func(T)) error {
	next := first
	for page := 0; next != "" && page < maxPages; page++ {
		var v T
		h, err := c.do(ctx, http.MethodGet, next, nil, &v)
		if err != nil {
			return err
		}
		each(v)
		next = nextLink(h)
	}
	return nil
}

// --- checks ---

type ghCheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	HTMLURL    string `json:"html_url"`
	DetailsURL string `json:"details_url"`
	ExternalID string `json:"external_id"`
	App        struct {
		Slug string `json:"slug"`
	} `json:"app"`
	Output struct {
		Title   string `json:"title"`
		Summary string `json:"summary"`
	} `json:"output"`
}

type ghCombinedStatus struct {
	State    string `json:"state"`
	Statuses []struct {
		Context     string `json:"context"`
		State       string `json:"state"`
		TargetURL   string `json:"target_url"`
		Description string `json:"description"`
	} `json:"statuses"`
}

var jobIDRe = regexp.MustCompile(`/job/(\d+)`)

func (g *GitHub) Checks(ctx context.Context, pr *model.PullRequest) (model.CheckStatus, error) {
	sha := ""
	if pr != nil {
		sha = pr.HeadSHA
	}
	if sha == "" {
		n, err := g.prNumber(pr)
		if err != nil {
			return model.CheckStatus{}, err
		}
		fresh, err := g.GetPR(ctx, strconv.Itoa(n))
		if err != nil {
			return model.CheckStatus{}, err
		}
		sha = fresh.HeadSHA
	}
	sha = url.PathEscape(sha)

	var checks []model.Check
	logFetches := 0
	err := getAll(ctx, g.api, g.repoPath("/commits/%s/check-runs?per_page=100", sha), 20, func(page struct {
		CheckRuns []ghCheckRun `json:"check_runs"`
	}) {
		for _, cr := range page.CheckRuns {
			c := model.Check{Name: cr.Name, Status: cr.Status, Conclusion: cr.Conclusion, URL: cr.HTMLURL}
			if c.URL == "" {
				c.URL = cr.DetailsURL
			}
			if cr.Status == "completed" && isFailedConclusion(cr.Conclusion) {
				c.Summary = checkSummary(cr.Output.Title, cr.Output.Summary)
				if cr.App.Slug == "github-actions" && logFetches < maxLogFetches {
					logFetches++
					if tail := g.jobLogTail(ctx, actionsJobID(cr)); tail != "" {
						if c.Summary != "" {
							c.Summary += "\n\n"
						}
						c.Summary += "--- log tail ---\n" + tail
					}
				}
			}
			checks = append(checks, c)
		}
	})
	if err != nil {
		return model.CheckStatus{}, err
	}

	var cs ghCombinedStatus
	if _, err := g.api.do(ctx, http.MethodGet, g.repoPath("/commits/%s/status?per_page=100", sha), nil, &cs); err != nil {
		return model.CheckStatus{}, err
	}
	for _, s := range cs.Statuses {
		c := model.Check{Name: s.Context, URL: s.TargetURL}
		switch s.State {
		case "pending":
			c.Status = "in_progress"
		case "success":
			c.Status, c.Conclusion = "completed", "success"
		default: // failure, error
			c.Status, c.Conclusion = "completed", "failure"
			c.Summary = truncate(s.Description, maxSummary)
		}
		checks = append(checks, c)
	}
	return model.CheckStatus{State: aggregateChecks(checks), Checks: checks}, nil
}

func checkSummary(title, summary string) string {
	s := strings.TrimSpace(title)
	if sm := strings.TrimSpace(summary); sm != "" {
		if s != "" {
			s += "\n"
		}
		s += sm
	}
	return truncate(s, maxSummary)
}

// actionsJobID extracts the Actions job id. For GitHub Actions the check run id
// equals the job id; details_url (".../actions/runs/R/job/J") is preferred.
func actionsJobID(cr ghCheckRun) int64 {
	if m := jobIDRe.FindStringSubmatch(cr.DetailsURL); m != nil {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			return n
		}
	}
	return cr.ID
}

var logTimestampRe = regexp.MustCompile(`(?m)^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z `)

// jobLogTail fetches the last lines of an Actions job log. Best-effort: any
// error yields "". Results are cached per job (logs of a finished job are immutable).
func (g *GitHub) jobLogTail(ctx context.Context, jobID int64) string {
	if jobID <= 0 {
		return ""
	}
	g.logMu.Lock()
	if t, ok := g.logCache[jobID]; ok {
		g.logMu.Unlock()
		return t
	}
	g.logMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.api.url(g.repoPath("/actions/jobs/%d/logs", jobID)), nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Authorization", "Bearer "+g.token)
	// The API redirects to blob storage; net/http drops Authorization on cross-host redirects.
	resp, err := g.api.hc.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return ""
	}
	tail := lastLines(logTimestampRe.ReplaceAllString(string(data), ""), logTailLines)
	tail = truncateTail(tail, maxLogTail)
	g.logMu.Lock()
	if len(g.logCache) > 256 {
		g.logCache = map[int64]string{}
	}
	g.logCache[jobID] = tail
	g.logMu.Unlock()
	return tail
}

func lastLines(s string, n int) string {
	s = strings.TrimRight(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// --- reviews & comments ---

type ghReview struct {
	ID   int64 `json:"id"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	State       string    `json:"state"`
	Body        string    `json:"body"`
	HTMLURL     string    `json:"html_url"`
	SubmittedAt time.Time `json:"submitted_at"`
}

func (g *GitHub) listReviews(ctx context.Context, n int) ([]ghReview, error) {
	var out []ghReview
	err := getAll(ctx, g.api, g.repoPath("/pulls/%d/reviews?per_page=100", n), 20, func(page []ghReview) {
		for _, r := range page {
			if r.State != "PENDING" {
				out = append(out, r)
			}
		}
	})
	return out, err
}

func (g *GitHub) Reviews(ctx context.Context, pr *model.PullRequest) ([]model.Review, error) {
	n, err := g.prNumber(pr)
	if err != nil {
		return nil, err
	}
	raw, err := g.listReviews(ctx, n)
	if err != nil {
		return nil, err
	}
	out := make([]model.Review, 0, len(raw))
	for _, r := range raw {
		out = append(out, model.Review{
			ID: strconv.FormatInt(r.ID, 10), Author: r.User.Login, State: r.State,
			Body: r.Body, SubmittedAt: r.SubmittedAt,
		})
	}
	return out, nil
}

type ghIssueComment struct {
	ID   int64 `json:"id"`
	User struct {
		Login string `json:"login"`
	} `json:"user"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
}

const reviewThreadsQuery = `query($owner:String!,$name:String!,$number:Int!,$after:String){
  repository(owner:$owner,name:$name){
    pullRequest(number:$number){
      reviewThreads(first:100,after:$after){
        pageInfo{hasNextPage endCursor}
        nodes{
          id isResolved isOutdated
          comments(first:100){nodes{databaseId author{login} body path line originalLine url createdAt}}
        }
      }
    }
  }
}`

type ghThreadsResp struct {
	Repository *struct {
		PullRequest *struct {
			ReviewThreads struct {
				PageInfo struct {
					HasNextPage bool   `json:"hasNextPage"`
					EndCursor   string `json:"endCursor"`
				} `json:"pageInfo"`
				Nodes []struct {
					ID         string `json:"id"`
					IsResolved bool   `json:"isResolved"`
					IsOutdated bool   `json:"isOutdated"`
					Comments   struct {
						Nodes []struct {
							DatabaseID int64 `json:"databaseId"`
							Author     *struct {
								Login string `json:"login"`
							} `json:"author"`
							Body         string    `json:"body"`
							Path         string    `json:"path"`
							Line         *int      `json:"line"`
							OriginalLine *int      `json:"originalLine"`
							URL          string    `json:"url"`
							CreatedAt    time.Time `json:"createdAt"`
						} `json:"nodes"`
					} `json:"comments"`
				} `json:"nodes"`
			} `json:"reviewThreads"`
		} `json:"pullRequest"`
	} `json:"repository"`
}

func (g *GitHub) Comments(ctx context.Context, pr *model.PullRequest) ([]model.Comment, error) {
	n, err := g.prNumber(pr)
	if err != nil {
		return nil, err
	}
	var out []model.Comment

	// Inline review threads (GraphQL: the only API exposing resolved state).
	var after *string
	for page := 0; page < 20; page++ {
		var resp ghThreadsResp
		vars := map[string]any{"owner": g.owner, "name": g.repo, "number": n, "after": after}
		if err := g.graphql(ctx, reviewThreadsQuery, vars, &resp); err != nil {
			return nil, err
		}
		if resp.Repository == nil || resp.Repository.PullRequest == nil {
			return nil, fmt.Errorf("github: pull request %d not found via GraphQL", n)
		}
		rt := resp.Repository.PullRequest.ReviewThreads
		for _, t := range rt.Nodes {
			for _, c := range t.Comments.Nodes {
				cm := model.Comment{
					ID: strconv.FormatInt(c.DatabaseID, 10), ThreadID: t.ID, Kind: model.CommentInline,
					Body: c.Body, Path: c.Path, URL: c.URL, CreatedAt: c.CreatedAt,
					Resolved: t.IsResolved, Outdated: t.IsOutdated,
				}
				if c.Author != nil {
					cm.Author = c.Author.Login
				}
				if c.Line != nil {
					cm.Line = *c.Line
				} else if c.OriginalLine != nil {
					cm.Line = *c.OriginalLine
				}
				out = append(out, cm)
			}
		}
		if !rt.PageInfo.HasNextPage || rt.PageInfo.EndCursor == "" {
			break
		}
		cur := rt.PageInfo.EndCursor
		after = &cur
	}

	// Review summary bodies.
	reviews, err := g.listReviews(ctx, n)
	if err != nil {
		return nil, err
	}
	for _, r := range reviews {
		if strings.TrimSpace(r.Body) == "" {
			continue
		}
		out = append(out, model.Comment{
			ID: strconv.FormatInt(r.ID, 10), Kind: model.CommentReview, Author: r.User.Login,
			Body: r.Body, URL: r.HTMLURL, CreatedAt: r.SubmittedAt,
		})
	}

	// Conversation comments.
	err = getAll(ctx, g.api, g.repoPath("/issues/%d/comments?per_page=100", n), 50, func(page []ghIssueComment) {
		for _, c := range page {
			out = append(out, model.Comment{
				ID: strconv.FormatInt(c.ID, 10), Kind: model.CommentIssue, Author: c.User.Login,
				Body: c.Body, URL: c.HTMLURL, CreatedAt: c.CreatedAt,
			})
		}
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (g *GitHub) Comment(ctx context.Context, pr *model.PullRequest, body string) error {
	n, err := g.prNumber(pr)
	if err != nil {
		return err
	}
	_, err = g.api.do(ctx, http.MethodPost, g.repoPath("/issues/%d/comments", n), map[string]string{"body": body}, nil)
	return err
}

const resolveThreadMutation = `mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{id isResolved}}}`

// Reply answers in-thread for inline comments, otherwise posts a conversation
// comment quoting the original. Resolving the thread is best-effort: only a
// failure to post the reply is returned.
func (g *GitHub) Reply(ctx context.Context, pr *model.PullRequest, c model.Comment, body string, resolve bool) error {
	n, err := g.prNumber(pr)
	if err != nil {
		return err
	}
	if c.Kind == model.CommentInline {
		id, perr := strconv.ParseInt(c.ID, 10, 64)
		if perr != nil {
			return fmt.Errorf("github: invalid inline comment id %q", c.ID)
		}
		_, err = g.api.do(ctx, http.MethodPost, g.repoPath("/pulls/%d/comments/%d/replies", n, id), map[string]string{"body": body}, nil)
	} else {
		err = g.Comment(ctx, pr, quote(c.Author, c.Body, 8)+"\n"+body)
	}
	if err != nil {
		return err
	}
	if resolve && c.ThreadID != "" {
		_ = g.graphql(ctx, resolveThreadMutation, map[string]any{"id": c.ThreadID}, nil)
	}
	return nil
}

func (g *GitHub) Merge(ctx context.Context, pr *model.PullRequest, method string) error {
	n, err := g.prNumber(pr)
	if err != nil {
		return err
	}
	switch method {
	case "":
		method = "squash"
	case "squash", "merge", "rebase":
	default:
		return fmt.Errorf("github: unknown merge method %q (squash|merge|rebase)", method)
	}
	in := map[string]any{"merge_method": method}
	if pr.HeadSHA != "" {
		in["sha"] = pr.HeadSHA // refuse to merge if the head moved since we checked it
	}
	_, err = g.api.do(ctx, http.MethodPut, g.repoPath("/pulls/%d/merge", n), in, nil)
	return err
}

// ClosePR closes the PR without merging (PATCH state=closed).
func (g *GitHub) ClosePR(ctx context.Context, pr *model.PullRequest) error {
	n, err := g.prNumber(pr)
	if err != nil {
		return err
	}
	_, err = g.api.do(ctx, http.MethodPatch, g.repoPath("/pulls/%d", n), map[string]any{"state": "closed"}, nil)
	return err
}

// SetPRBase retargets the PR (PATCH base).
func (g *GitHub) SetPRBase(ctx context.Context, pr *model.PullRequest, base string) error {
	n, err := g.prNumber(pr)
	if err != nil {
		return err
	}
	_, err = g.api.do(ctx, http.MethodPatch, g.repoPath("/pulls/%d", n), map[string]any{"base": base}, nil)
	return err
}

// --- GraphQL ---

type gqlError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func (g *GitHub) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []gqlError      `json:"errors"`
	}
	if _, err := g.api.do(ctx, http.MethodPost, g.gqlURL, map[string]any{"query": query, "variables": vars}, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		msgs := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			if e.Type != "" {
				msgs = append(msgs, e.Type+": "+e.Message)
			} else {
				msgs = append(msgs, e.Message)
			}
		}
		return fmt.Errorf("github graphql: %s", truncate(strings.Join(msgs, "; "), maxErrBody))
	}
	if out != nil && len(resp.Data) > 0 {
		return json.Unmarshal(resp.Data, out)
	}
	return nil
}
