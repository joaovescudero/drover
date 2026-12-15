package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

const (
	ghDefaultAPI   = "https://api.github.com"
	ghPageSize     = 50
	ghMaxIssues    = 200
	ghMaxComments  = 10
	ghStatusPrefix = "status:"
)

// GitHubIssues is a GitHub Issues tracker using a PAT and polling.
type GitHubIssues struct {
	cfg        config.TrackerConfig
	api        *apiClient
	graphqlURL string
	token      string // for gh (GH_TOKEN); never logged
}

// NewGitHubIssues builds a GitHub Issues tracker for cfg.Owner/cfg.Repo.
func NewGitHubIssues(cfg config.TrackerConfig, sec *secrets.Resolver) (*GitHubIssues, error) {
	if cfg.Owner == "" || cfg.Repo == "" {
		return nil, errors.New("github_issues: tracker.owner and tracker.repo are required")
	}
	if sec == nil {
		sec = secrets.NewStatic("", nil)
	}
	token, err := sec.Resolve(cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("github_issues: resolve token: %w", err)
	}
	if token == "" {
		return nil, errors.New("github_issues: tracker.token is required")
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.APIURL), "/")
	if base == "" {
		base = ghDefaultAPI
	}
	auth := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
	headers := map[string]string{
		"User-Agent":           "drover",
		"Accept":               "application/vnd.github+json",
		"X-GitHub-Api-Version": "2022-11-28",
	}
	return &GitHubIssues{
		cfg:        cfg,
		api:        newAPIClient(base, auth, headers),
		graphqlURL: graphqlEndpoint(base),
		token:      token,
	}, nil
}

// graphqlEndpoint derives the GraphQL URL from the REST base
// (api.github.com -> /graphql, GHES https://host/api/v3 -> /api/graphql).
func graphqlEndpoint(base string) string {
	if strings.HasSuffix(base, "/api/v3") {
		return strings.TrimSuffix(base, "/v3") + "/graphql"
	}
	return base + "/graphql"
}

type ghUser struct {
	Login string `json:"login"`
}

type ghIssue struct {
	Number   int    `json:"number"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	HTMLURL  string `json:"html_url"`
	State    string `json:"state"`
	Comments int    `json:"comments"`
	Labels   []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Assignee    *ghUser  `json:"assignee"`
	Assignees   []ghUser `json:"assignees"`
	PullRequest *struct {
		URL string `json:"url"`
	} `json:"pull_request"`
}

func ghToTask(is ghIssue) model.Task {
	t := model.Task{
		Key:         strconv.Itoa(is.Number),
		Title:       is.Title,
		Description: is.Body,
		URL:         is.HTMLURL,
		Status:      is.State,
		Type:        "issue",
	}
	statusLabel := ""
	for _, l := range is.Labels {
		t.Labels = append(t.Labels, l.Name)
		if statusLabel == "" && strings.HasPrefix(strings.ToLower(l.Name), ghStatusPrefix) {
			statusLabel = strings.TrimSpace(l.Name[len(ghStatusPrefix):])
		}
	}
	if statusLabel != "" && is.State == "open" {
		t.Status = statusLabel
	}
	if is.Assignee != nil {
		t.Assignee = is.Assignee.Login
	} else if len(is.Assignees) > 0 {
		t.Assignee = is.Assignees[0].Login
	}
	return t
}

func (g *GitHubIssues) repoPath() string {
	return "/repos/" + url.PathEscape(g.cfg.Owner) + "/" + url.PathEscape(g.cfg.Repo)
}

func (g *GitHubIssues) issuePath(key string) (string, int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(key), "#"))
	if err != nil || n <= 0 {
		return "", 0, fmt.Errorf("github_issues: invalid issue key %q", key)
	}
	return fmt.Sprintf("%s/issues/%d", g.repoPath(), n), n, nil
}

// ListReady searches open issues matching cfg.Query (pull requests excluded).
func (g *GitHubIssues) ListReady(ctx context.Context) ([]model.Task, error) {
	q := fmt.Sprintf("repo:%s/%s is:issue is:open", g.cfg.Owner, g.cfg.Repo)
	if s := strings.TrimSpace(g.cfg.Query); s != "" {
		q += " " + s
	}
	var tasks []model.Task
	for page := 1; len(tasks) < ghMaxIssues; page++ {
		var resp struct {
			Items []ghIssue `json:"items"`
		}
		path := fmt.Sprintf("/search/issues?q=%s&per_page=%d&page=%d", url.QueryEscape(q), ghPageSize, page)
		if err := g.api.do(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, fmt.Errorf("github_issues search: %w", err)
		}
		for _, is := range resp.Items {
			if is.PullRequest != nil {
				continue
			}
			if len(tasks) >= ghMaxIssues {
				break
			}
			tasks = append(tasks, ghToTask(is))
		}
		if len(resp.Items) < ghPageSize {
			break
		}
	}
	return tasks, nil
}

// Get fetches an issue and appends its latest comments to the description.
func (g *GitHubIssues) Get(ctx context.Context, key string) (model.Task, error) {
	path, _, err := g.issuePath(key)
	if err != nil {
		return model.Task{}, err
	}
	var is ghIssue
	if err := g.api.do(ctx, http.MethodGet, path, nil, &is); err != nil {
		return model.Task{}, fmt.Errorf("github_issues get %s: %w", key, err)
	}
	t := ghToTask(is)
	comments, err := g.lastComments(ctx, path, is.Comments)
	if err != nil {
		return model.Task{}, fmt.Errorf("github_issues comments %s: %w", key, err)
	}
	if len(comments) > 0 {
		t.Description = strings.TrimSpace(t.Description + "\n\n## Comments\n\n" + strings.Join(comments, "\n\n"))
	}
	return t, nil
}

type ghComment struct {
	User      ghUser `json:"user"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

// lastComments returns the latest ghMaxComments comments, oldest first.
// The issue comments API only sorts ascending, so use the issue's comment
// count to fetch the last page(s) directly.
func (g *GitHubIssues) lastComments(ctx context.Context, issuePath string, count int) ([]string, error) {
	if count <= 0 {
		return nil, nil
	}
	last := (count + ghMaxComments - 1) / ghMaxComments
	var all []ghComment
	for page := max(1, last-1); page <= last; page++ {
		var batch []ghComment
		path := fmt.Sprintf("%s/comments?per_page=%d&page=%d", issuePath, ghMaxComments, page)
		if err := g.api.do(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
	}
	if len(all) > ghMaxComments {
		all = all[len(all)-ghMaxComments:]
	}
	out := make([]string, 0, len(all))
	for _, c := range all {
		h := "**@" + c.User.Login + "**"
		if c.CreatedAt != "" {
			h += " (" + c.CreatedAt + ")"
		}
		out = append(out, h+":\n"+strings.TrimSpace(c.Body))
	}
	return out, nil
}

// ghAction is one parsed Transition action.
type ghAction struct {
	kind  string // label | unlabel | close | reopen | assign | project
	arg   string
	projN int
}

// parseGHActions parses a comma-separated action list:
//
//	label:x            add label x
//	-label:x           remove label x (missing label ignored)
//	close / reopen     change issue state
//	assign:@me|login   add assignee
//	project:N:Option   set Projects v2 "Status" field of project N
func parseGHActions(spec string) ([]ghAction, error) {
	var out []ghAction
	for _, raw := range strings.Split(spec, ",") {
		a := strings.TrimSpace(raw)
		if a == "" {
			continue
		}
		low := strings.ToLower(a)
		switch {
		case low == "close":
			out = append(out, ghAction{kind: "close"})
		case low == "reopen":
			out = append(out, ghAction{kind: "reopen"})
		case strings.HasPrefix(low, "-label:"):
			v := strings.TrimSpace(a[len("-label:"):])
			if v == "" {
				return nil, fmt.Errorf("github_issues: empty label in action %q", a)
			}
			out = append(out, ghAction{kind: "unlabel", arg: v})
		case strings.HasPrefix(low, "label:"):
			v := strings.TrimSpace(a[len("label:"):])
			if v == "" {
				return nil, fmt.Errorf("github_issues: empty label in action %q", a)
			}
			out = append(out, ghAction{kind: "label", arg: v})
		case strings.HasPrefix(low, "assign:"):
			v := strings.TrimSpace(a[len("assign:"):])
			if v == "" {
				return nil, fmt.Errorf("github_issues: empty assignee in action %q", a)
			}
			out = append(out, ghAction{kind: "assign", arg: v})
		case strings.HasPrefix(low, "project:"):
			rest := a[len("project:"):]
			num, opt, ok := strings.Cut(rest, ":")
			n, err := strconv.Atoi(strings.TrimSpace(num))
			opt = strings.TrimSpace(opt)
			if !ok || err != nil || n <= 0 || opt == "" {
				return nil, fmt.Errorf("github_issues: invalid project action %q (want project:<number>:<Status option>)", a)
			}
			out = append(out, ghAction{kind: "project", projN: n, arg: opt})
		default:
			return nil, fmt.Errorf("github_issues: unknown transition action %q (supported: label:x, -label:x, close, reopen, assign:@me, project:N:Status)", a)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("github_issues: empty transition")
	}
	return out, nil
}

// Transition applies a comma-separated list of actions (see parseGHActions).
// All actions are validated before any is executed.
func (g *GitHubIssues) Transition(ctx context.Context, key, to string) error {
	path, num, err := g.issuePath(key)
	if err != nil {
		return err
	}
	actions, err := parseGHActions(to)
	if err != nil {
		return err
	}
	for _, a := range actions {
		var err error
		switch a.kind {
		case "label":
			err = g.api.do(ctx, http.MethodPost, path+"/labels", map[string]any{"labels": []string{a.arg}}, nil)
		case "unlabel":
			err = g.api.do(ctx, http.MethodDelete, path+"/labels/"+url.PathEscape(a.arg), nil, nil)
			if isStatus(err, http.StatusNotFound) {
				err = nil
			}
		case "close":
			err = g.api.do(ctx, http.MethodPatch, path, map[string]any{"state": "closed"}, nil)
		case "reopen":
			err = g.api.do(ctx, http.MethodPatch, path, map[string]any{"state": "open"}, nil)
		case "assign":
			login := strings.TrimPrefix(a.arg, "@")
			if strings.EqualFold(a.arg, "@me") {
				var u ghUser
				if err = g.api.do(ctx, http.MethodGet, "/user", nil, &u); err == nil {
					login = u.Login
				}
			}
			if err == nil {
				err = g.api.do(ctx, http.MethodPost, path+"/assignees", map[string]any{"assignees": []string{login}}, nil)
			}
		case "project":
			err = g.setProjectStatus(ctx, num, a.projN, a.arg)
		}
		if err != nil {
			return fmt.Errorf("github_issues transition #%d (%s %s): %w", num, a.kind, a.arg, err)
		}
	}
	return nil
}

// Comment posts a comment on the issue.
func (g *GitHubIssues) Comment(ctx context.Context, key, body string) error {
	path, _, err := g.issuePath(key)
	if err != nil {
		return err
	}
	if err := g.api.do(ctx, http.MethodPost, path+"/comments", map[string]any{"body": body}, nil); err != nil {
		return fmt.Errorf("github_issues comment %s: %w", key, err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Projects v2 (GraphQL)

type gqlError struct {
	Message string `json:"message"`
}

func (g *GitHubIssues) graphql(ctx context.Context, query string, vars map[string]any, out any) error {
	var resp struct {
		Data   any        `json:"data"`
		Errors []gqlError `json:"errors"`
	}
	resp.Data = out
	if err := g.api.do(ctx, http.MethodPost, g.graphqlURL, map[string]any{"query": query, "variables": vars}, &resp); err != nil {
		return err
	}
	if len(resp.Errors) > 0 {
		msgs := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("graphql: %s", truncate(strings.Join(msgs, "; "), maxErrBody))
	}
	return nil
}

const ghProjectItemsQuery = `query($owner:String!,$repo:String!,$number:Int!){
  repository(owner:$owner,name:$repo){
    issue(number:$number){
      projectItems(first:50){
        nodes{
          id
          project{
            id number title
            field(name:"Status"){
              ... on ProjectV2SingleSelectField{ id name options{ id name } }
            }
          }
        }
      }
    }
  }
}`

const ghSetStatusMutation = `mutation($project:ID!,$item:ID!,$field:ID!,$option:String!){
  updateProjectV2ItemFieldValue(input:{projectId:$project,itemId:$item,fieldId:$field,value:{singleSelectOptionId:$option}}){
    projectV2Item{ id }
  }
}`

// setProjectStatus sets the "Status" single-select field of the issue's item
// in Projects v2 project number projN to the option named optName.
func (g *GitHubIssues) setProjectStatus(ctx context.Context, issueNum, projN int, optName string) error {
	var data struct {
		Repository *struct {
			Issue *struct {
				ProjectItems struct {
					Nodes []struct {
						ID      string `json:"id"`
						Project struct {
							ID     string `json:"id"`
							Number int    `json:"number"`
							Title  string `json:"title"`
							Field  *struct {
								ID      string `json:"id"`
								Name    string `json:"name"`
								Options []struct {
									ID   string `json:"id"`
									Name string `json:"name"`
								} `json:"options"`
							} `json:"field"`
						} `json:"project"`
					} `json:"nodes"`
				} `json:"projectItems"`
			} `json:"issue"`
		} `json:"repository"`
	}
	vars := map[string]any{"owner": g.cfg.Owner, "repo": g.cfg.Repo, "number": issueNum}
	if err := g.graphql(ctx, ghProjectItemsQuery, vars, &data); err != nil {
		return err
	}
	if data.Repository == nil || data.Repository.Issue == nil {
		return fmt.Errorf("issue #%d not found via GraphQL", issueNum)
	}
	var inProjects []string
	for _, it := range data.Repository.Issue.ProjectItems.Nodes {
		inProjects = append(inProjects, fmt.Sprintf("#%d %q", it.Project.Number, it.Project.Title))
		if it.Project.Number != projN {
			continue
		}
		f := it.Project.Field
		if f == nil || f.ID == "" {
			return fmt.Errorf("project #%d (%s) has no single-select field named \"Status\"", projN, it.Project.Title)
		}
		var names []string
		for _, o := range f.Options {
			if strings.EqualFold(o.Name, optName) {
				vars := map[string]any{"project": it.Project.ID, "item": it.ID, "field": f.ID, "option": o.ID}
				return g.graphql(ctx, ghSetStatusMutation, vars, &struct{}{})
			}
			names = append(names, o.Name)
		}
		return fmt.Errorf("project #%d Status has no option %q; available: [%s]", projN, optName, strings.Join(names, ", "))
	}
	return fmt.Errorf("issue #%d is not in project #%d (it is in: [%s]); add it to the project first",
		issueNum, projN, strings.Join(inProjects, ", "))
}
