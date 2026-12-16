package vcs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/httpapi"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/textutil"
)

const (
	maxSummary    = 4 << 10
	maxLogTail    = 8 << 10
	logTailLines  = 150
	maxLogFetches = 3
)

type GitHub struct {
	owner, repo string
	token       string
	gitUser     string
	api         *httpapi.GitHub

	logMu    sync.Mutex
	logCache map[int64]string
}

var _ Provider = (*GitHub)(nil)

func newGitHub(cfg config.RepoConfig, sec *secrets.Resolver) (*GitHub, error) {
	if cfg.Owner == "" || cfg.Repo == "" {
		return nil, fmt.Errorf("github repo %s: owner and repo are required", cfg.Name)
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
		gitUser = httpapi.GitTokenUser
	}
	api, err := httpapi.NewGitHub(cfg.APIURL, token)
	if err != nil {
		return nil, fmt.Errorf("github repo %s: %w", cfg.Name, err)
	}
	return &GitHub{
		owner: cfg.Owner, repo: cfg.Repo,
		token: token, gitUser: gitUser, api: api,
		logCache: map[int64]string{},
	}, nil
}

func (g *GitHub) CloneURL() string {
	return fmt.Sprintf("https://%s/%s/%s.git", g.api.WebHost(), g.owner, g.repo)
}

func (g *GitHub) GitCredentials() (string, string) { return g.gitUser, g.token }

func (g *GitHub) repoPath(format string, a ...any) string {
	return fmt.Sprintf("/repos/%s/%s", url.PathEscape(g.owner), url.PathEscape(g.repo)) + fmt.Sprintf(format, a...)
}

type ghPR struct {
	Number         int     `json:"number"`
	HTMLURL        string  `json:"html_url"`
	Title          string  `json:"title"`
	Body           string  `json:"body"`
	State          string  `json:"state"`
	Draft          bool    `json:"draft"`
	Merged         bool    `json:"merged"`
	MergedAt       *string `json:"merged_at"`
	MergeableState string  `json:"mergeable_state"`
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
	state := model.PROpen
	switch {
	case merged:
		state = model.PRMerged
	case p.State == "closed":
		state = model.PRClosed
	}
	return &model.PullRequest{
		ID: strconv.Itoa(p.Number), Number: p.Number, URL: p.HTMLURL, Title: p.Title,
		Branch: p.Head.Ref, Base: p.Base.Ref, State: state, HeadSHA: p.Head.SHA,
		Draft: p.Draft, Merged: merged, Conflicts: state == model.PROpen && p.MergeableState == "dirty",
		Body: p.Body,
	}
}

func (g *GitHub) FindOpenPR(ctx context.Context, branch string) (*model.PullRequest, error) {
	q := url.Values{"head": {g.owner + ":" + branch}, "state": {"open"}, "per_page": {"10"}}
	var prs []ghPR
	if _, err := g.api.Do(ctx, http.MethodGet, g.repoPath("/pulls?%s", q.Encode()), nil, &prs); err != nil {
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
	in := map[string]any{"title": opts.Title, "body": opts.Body, "head": opts.Branch, "base": opts.Base, "draft": opts.Draft}
	var pr ghPR
	_, err := g.api.Do(ctx, http.MethodPost, g.repoPath("/pulls"), in, &pr)
	if err != nil {
		var ae *httpapi.APIError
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
	n, err := parsePRID("github", id)
	if err != nil {
		return nil, err
	}
	var pr ghPR
	if _, err := g.api.Do(ctx, http.MethodGet, g.repoPath("/pulls/%d", n), nil, &pr); err != nil {
		return nil, err
	}
	return pr.toModel(), nil
}

var linkNextRe = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="next"`)

func nextLink(h http.Header) string {
	for _, l := range h.Values("Link") {
		if m := linkNextRe.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	return ""
}

func getAll[T any](ctx context.Context, c *httpapi.GitHub, first string, maxPages int, each func(T)) error {
	next := first
	for page := 0; next != "" && page < maxPages; page++ {
		var v T
		h, err := c.Do(ctx, http.MethodGet, next, nil, &v)
		if err != nil {
			return err
		}
		each(v)
		next = nextLink(h)
	}
	return nil
}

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
		n, err := prNumber("github", pr)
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

	var runs []ghCheckRun
	err := getAll(ctx, g.api, g.repoPath("/commits/%s/check-runs?per_page=100", sha), 20, func(page struct {
		CheckRuns []ghCheckRun `json:"check_runs"`
	}) {
		runs = append(runs, page.CheckRuns...)
	})
	if err != nil {
		return model.CheckStatus{}, err
	}

	var checks []model.Check
	logFetches := 0
	for _, cr := range latestCheckRuns(runs) {
		c := model.Check{Name: cr.Name, Status: cr.Status, Conclusion: cr.Conclusion, URL: cr.HTMLURL}
		if c.URL == "" {
			c.URL = cr.DetailsURL
		}
		if c.Failed() {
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

	var cs ghCombinedStatus
	if _, err := g.api.Do(ctx, http.MethodGet, g.repoPath("/commits/%s/status?per_page=100", sha), nil, &cs); err != nil {
		return model.CheckStatus{}, err
	}
	for _, s := range cs.Statuses {
		c := model.Check{Name: s.Context, URL: s.TargetURL}
		switch s.State {
		case "pending":
			c.Status = model.CheckInProgress
		case "success":
			c.Status, c.Conclusion = model.CheckCompleted, model.ConclusionSuccess
		default:
			c.Status, c.Conclusion = model.CheckCompleted, model.ConclusionFailure
			c.Summary = textutil.Truncate(s.Description, maxSummary)
		}
		checks = append(checks, c)
	}
	return model.CheckStatus{State: aggregateChecks(checks), Checks: checks}, nil
}

func latestCheckRuns(runs []ghCheckRun) []ghCheckRun {
	type key struct{ app, name string }
	idx := map[key]int{}
	var out []ghCheckRun
	for _, cr := range runs {
		k := key{cr.App.Slug, cr.Name}
		if i, ok := idx[k]; ok {
			if cr.ID > out[i].ID {
				out[i] = cr
			}
			continue
		}
		idx[k] = len(out)
		out = append(out, cr)
	}
	return out
}

func checkSummary(title, summary string) string {
	s := strings.TrimSpace(title)
	if sm := strings.TrimSpace(summary); sm != "" {
		if s != "" {
			s += "\n"
		}
		s += sm
	}
	return textutil.Truncate(s, maxSummary)
}

func actionsJobID(cr ghCheckRun) int64 {
	if m := jobIDRe.FindStringSubmatch(cr.DetailsURL); m != nil {
		if n, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			return n
		}
	}
	return cr.ID
}

var logTimestampRe = regexp.MustCompile(`(?m)^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z `)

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
	data, _, err := g.api.Raw(ctx, http.MethodGet, g.repoPath("/actions/jobs/%d/logs", jobID), nil, nil)
	if err != nil {
		return ""
	}
	tail := textutil.LastLines(logTimestampRe.ReplaceAllString(string(data), ""), logTailLines)
	tail = textutil.Tail(tail, maxLogTail)
	g.logMu.Lock()
	if len(g.logCache) > 256 {
		g.logCache = map[int64]string{}
	}
	g.logCache[jobID] = tail
	g.logMu.Unlock()
	return tail
}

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
	n, err := prNumber("github", pr)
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
	n, err := prNumber("github", pr)
	if err != nil {
		return nil, err
	}
	var out []model.Comment

	var after *string
	for page := 0; page < 20; page++ {
		var resp ghThreadsResp
		vars := map[string]any{"owner": g.owner, "name": g.repo, "number": n, "after": after}
		if err := g.api.GraphQL(ctx, reviewThreadsQuery, vars, &resp); err != nil {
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
	n, err := prNumber("github", pr)
	if err != nil {
		return err
	}
	_, err = g.api.Do(ctx, http.MethodPost, g.repoPath("/issues/%d/comments", n), map[string]string{"body": body}, nil)
	return err
}

const resolveThreadMutation = `mutation($id:ID!){resolveReviewThread(input:{threadId:$id}){thread{id isResolved}}}`

func (g *GitHub) Reply(ctx context.Context, pr *model.PullRequest, c model.Comment, body string, resolve bool) error {
	n, err := prNumber("github", pr)
	if err != nil {
		return err
	}
	if c.Kind == model.CommentInline {
		id, perr := strconv.ParseInt(c.ID, 10, 64)
		if perr != nil {
			return fmt.Errorf("github: invalid inline comment id %q", c.ID)
		}
		_, err = g.api.Do(ctx, http.MethodPost, g.repoPath("/pulls/%d/comments/%d/replies", n, id), map[string]string{"body": body}, nil)
	} else {
		err = g.Comment(ctx, pr, quote(c.Author, c.Body, 8)+"\n"+body)
	}
	if err != nil {
		return err
	}
	if resolve && c.ThreadID != "" {
		if err := g.api.GraphQL(ctx, resolveThreadMutation, map[string]any{"id": c.ThreadID}, nil); err != nil {
			return notResolved(err)
		}
	}
	return nil
}

func (g *GitHub) Merge(ctx context.Context, pr *model.PullRequest, method string) error {
	n, err := prNumber("github", pr)
	if err != nil {
		return err
	}
	method, err = mergeMethod("github", method)
	if err != nil {
		return err
	}
	in := map[string]any{"merge_method": method}
	if pr.HeadSHA != "" {
		in["sha"] = pr.HeadSHA
	}
	_, err = g.api.Do(ctx, http.MethodPut, g.repoPath("/pulls/%d/merge", n), in, nil)
	return mergeError(err)
}

func (g *GitHub) ClosePR(ctx context.Context, pr *model.PullRequest) error {
	n, err := prNumber("github", pr)
	if err != nil {
		return err
	}
	_, err = g.api.Do(ctx, http.MethodPatch, g.repoPath("/pulls/%d", n), map[string]any{"state": "closed"}, nil)
	return err
}

func (g *GitHub) SetPRBase(ctx context.Context, pr *model.PullRequest, base string) error {
	n, err := prNumber("github", pr)
	if err != nil {
		return err
	}
	_, err = g.api.Do(ctx, http.MethodPatch, g.repoPath("/pulls/%d", n), map[string]any{"base": base}, nil)
	return err
}

func quote(author, text string, maxLines int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) > maxLines {
		lines = append(lines[:maxLines], "…")
	}
	var b strings.Builder
	if author != "" {
		fmt.Fprintf(&b, "> @%s wrote:\n", author)
	}
	for _, l := range lines {
		b.WriteString("> ")
		b.WriteString(l)
		b.WriteString("\n")
	}
	return b.String()
}
