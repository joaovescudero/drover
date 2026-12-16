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
	"github.com/joaovescudero/drover/internal/httpapi"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

const ghStatusPrefix = "status:"

type GitHubIssues struct {
	cfg   config.TrackerConfig
	api   *httpapi.GitHub
	token string
}

func newGitHubIssues(cfg config.TrackerConfig, sec *secrets.Resolver) (*GitHubIssues, error) {
	if cfg.Owner == "" || cfg.Repo == "" {
		return nil, errors.New("github_issues: tracker.owner and tracker.repo are required")
	}
	token, err := sec.Resolve(cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("github_issues: resolve token: %w", err)
	}
	if token == "" {
		return nil, errors.New("github_issues: tracker.token is required")
	}
	api, err := httpapi.NewGitHub(cfg.APIURL, token)
	if err != nil {
		return nil, fmt.Errorf("github_issues: %w", err)
	}
	return &GitHubIssues{cfg: cfg, api: api, token: token}, nil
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

func (g *GitHubIssues) ListReady(ctx context.Context) ([]model.Task, error) {
	q := fmt.Sprintf("repo:%s/%s is:issue is:open", g.cfg.Owner, g.cfg.Repo)
	if s := strings.TrimSpace(g.cfg.Query); s != "" {
		q += " " + s
	}
	var tasks []model.Task
	for page := 1; len(tasks) < maxIssues; page++ {
		var resp struct {
			Items []ghIssue `json:"items"`
		}
		path := fmt.Sprintf("/search/issues?q=%s&per_page=%d&page=%d", url.QueryEscape(q), pageSize, page)
		if _, err := g.api.Do(ctx, http.MethodGet, path, nil, &resp); err != nil {
			return nil, fmt.Errorf("github_issues search: %w", err)
		}
		for _, is := range resp.Items {
			if is.PullRequest != nil {
				continue
			}
			if len(tasks) >= maxIssues {
				break
			}
			tasks = append(tasks, ghToTask(is))
		}
		if len(resp.Items) < pageSize {
			break
		}
	}
	return tasks, nil
}

func (g *GitHubIssues) Get(ctx context.Context, key string) (model.Task, error) {
	path, _, err := g.issuePath(key)
	if err != nil {
		return model.Task{}, err
	}
	var is ghIssue
	if _, err := g.api.Do(ctx, http.MethodGet, path, nil, &is); err != nil {
		return model.Task{}, fmt.Errorf("github_issues get %s: %w", key, err)
	}
	t := ghToTask(is)
	comments, err := g.lastComments(ctx, path, is.Comments)
	if err != nil {
		return model.Task{}, fmt.Errorf("github_issues comments %s: %w", key, err)
	}
	t.Description = withComments(t.Description, comments)
	return t, nil
}

type ghComment struct {
	User      ghUser `json:"user"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

func (g *GitHubIssues) lastComments(ctx context.Context, issuePath string, count int) ([]string, error) {
	if count <= 0 {
		return nil, nil
	}
	last := (count + maxComments - 1) / maxComments
	var all []ghComment
	for page := max(1, last-1); page <= last; page++ {
		var batch []ghComment
		path := fmt.Sprintf("%s/comments?per_page=%d&page=%d", issuePath, maxComments, page)
		if _, err := g.api.Do(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
	}
	if len(all) > maxComments {
		all = all[len(all)-maxComments:]
	}
	out := make([]string, 0, len(all))
	for _, c := range all {
		out = append(out, comment("@"+c.User.Login, c.CreatedAt, strings.TrimSpace(c.Body)))
	}
	return out, nil
}

type ghAction struct {
	kind  string
	arg   string
	projN int
	raw   string
}

func parseGHActions(spec string) ([]ghAction, error) {
	var out []ghAction
	for _, raw := range strings.Split(spec, ",") {
		a := strings.TrimSpace(raw)
		if a == "" {
			continue
		}
		low := strings.ToLower(a)
		act := ghAction{raw: a}
		switch {
		case low == "close":
			act.kind = "close"
		case low == "reopen":
			act.kind = "reopen"
		case strings.HasPrefix(low, "-label:"):
			act.kind, act.arg = "unlabel", strings.TrimSpace(a[len("-label:"):])
			if act.arg == "" {
				return nil, fmt.Errorf("github_issues: empty label in action %q", a)
			}
		case strings.HasPrefix(low, "label:"):
			act.kind, act.arg = "label", strings.TrimSpace(a[len("label:"):])
			if act.arg == "" {
				return nil, fmt.Errorf("github_issues: empty label in action %q", a)
			}
		case strings.HasPrefix(low, "assign:"):
			act.kind, act.arg = "assign", strings.TrimSpace(a[len("assign:"):])
			if act.arg == "" {
				return nil, fmt.Errorf("github_issues: empty assignee in action %q", a)
			}
		case strings.HasPrefix(low, "project:"):
			num, opt, ok := strings.Cut(a[len("project:"):], ":")
			n, err := strconv.Atoi(strings.TrimSpace(num))
			opt = strings.TrimSpace(opt)
			if !ok || err != nil || n <= 0 || opt == "" {
				return nil, fmt.Errorf("github_issues: invalid project action %q (want project:<number>:<Status option>)", a)
			}
			act.kind, act.projN, act.arg = "project", n, opt
		default:
			return nil, fmt.Errorf("github_issues: unknown transition action %q (supported: label:x, -label:x, close, reopen, assign:@me, project:N:Status)", a)
		}
		out = append(out, act)
	}
	if len(out) == 0 {
		return nil, errors.New("github_issues: empty transition")
	}
	return out, nil
}

func (g *GitHubIssues) splitTransition(to string) []transitionPart {
	actions, err := parseGHActions(to)
	if err != nil {
		return []transitionPart{{config.WriteTaskStatus, to}}
	}
	parts := make([]transitionPart, 0, len(actions))
	for _, a := range actions {
		kind := config.WriteTaskStatus
		if a.kind == "label" || a.kind == "unlabel" {
			kind = config.WriteTaskLabels
		}
		parts = append(parts, transitionPart{kind, a.raw})
	}
	return parts
}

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
			_, err = g.api.Do(ctx, http.MethodPost, path+"/labels", map[string]any{"labels": []string{a.arg}}, nil)
		case "unlabel":
			_, err = g.api.Do(ctx, http.MethodDelete, path+"/labels/"+url.PathEscape(a.arg), nil, nil)
			if httpapi.IsStatus(err, http.StatusNotFound) {
				err = nil
			}
		case "close":
			_, err = g.api.Do(ctx, http.MethodPatch, path, map[string]any{"state": "closed"}, nil)
		case "reopen":
			_, err = g.api.Do(ctx, http.MethodPatch, path, map[string]any{"state": "open"}, nil)
		case "assign":
			var login string
			if login, err = g.api.Login(ctx, a.arg); err == nil {
				_, err = g.api.Do(ctx, http.MethodPost, path+"/assignees", map[string]any{"assignees": []string{login}}, nil)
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

func (g *GitHubIssues) Comment(ctx context.Context, key, body string) error {
	path, _, err := g.issuePath(key)
	if err != nil {
		return err
	}
	if _, err := g.api.Do(ctx, http.MethodPost, path+"/comments", map[string]any{"body": body}, nil); err != nil {
		return fmt.Errorf("github_issues comment %s: %w", key, err)
	}
	return nil
}

func (g *GitHubIssues) Create(ctx context.Context, d model.TaskDraft) (model.Task, error) {
	if len(d.Attachments) > 0 {
		if t, ok := g.createWithGH(ctx, d); ok {
			return t, nil
		}
	}
	body := map[string]any{"title": d.Title, "body": d.Description}
	if len(d.Labels) > 0 {
		body["labels"] = d.Labels
	}
	if a := g.cfg.Create.Assignee; a != "" {
		if login, err := g.api.Login(ctx, a); err != nil {
			d.Warnf("github_issues create: issue left unassigned: %v", err)
		} else {
			body["assignees"] = []string{login}
		}
	}
	var is ghIssue
	if _, err := g.api.Do(ctx, http.MethodPost, g.repoPath()+"/issues", body, &is); err != nil {
		return model.Task{}, fmt.Errorf("github_issues create: %w", err)
	}
	return ghToTask(is), nil
}

func (g *GitHubIssues) Update(ctx context.Context, key string, u model.TaskUpdate) error {
	path, _, err := g.issuePath(key)
	if err != nil {
		return err
	}
	body := map[string]any{}
	if u.Title != nil {
		body["title"] = *u.Title
	}
	if u.Description != nil {
		body["body"] = *u.Description
	}
	if len(body) == 0 {
		return nil
	}
	if _, err := g.api.Do(ctx, http.MethodPatch, path, body, nil); err != nil {
		return fmt.Errorf("github_issues update %s: %w", key, err)
	}
	return nil
}

const ghChildrenQuery = `query($owner:String!,$repo:String!,$number:Int!,$after:String){
  repository(owner:$owner,name:$repo){
    issue(number:$number){
      number title body url state
      labels(first:50){ nodes{ name } }
      subIssues(first:50, after:$after){
        pageInfo{ hasNextPage endCursor }
        nodes{
          number title body url state
          repository{ nameWithOwner }
          labels(first:50){ nodes{ name } }
          assignees(first:5){ nodes{ login } }
          blockedBy(first:50){ nodes{ number state repository{ nameWithOwner } } }
        }
      }
    }
  }
}`

type ghGQLIssue struct {
	Number     int    `json:"number"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	URL        string `json:"url"`
	State      string `json:"state"`
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	Assignees struct {
		Nodes []ghUser `json:"nodes"`
	} `json:"assignees"`
	BlockedBy struct {
		Nodes []struct {
			Number     int    `json:"number"`
			State      string `json:"state"`
			Repository struct {
				NameWithOwner string `json:"nameWithOwner"`
			} `json:"repository"`
		} `json:"nodes"`
	} `json:"blockedBy"`
}

func (g *GitHubIssues) gqlTask(is ghGQLIssue) model.Task {
	gi := ghIssue{Number: is.Number, Title: is.Title, Body: is.Body, HTMLURL: is.URL, State: strings.ToLower(is.State)}
	for _, l := range is.Labels.Nodes {
		gi.Labels = append(gi.Labels, struct {
			Name string `json:"name"`
		}{l.Name})
	}
	gi.Assignees = is.Assignees.Nodes
	return ghToTask(gi)
}

func (g *GitHubIssues) ghKey(nameWithOwner string, number int) string {
	if nameWithOwner == "" || strings.EqualFold(nameWithOwner, g.cfg.Owner+"/"+g.cfg.Repo) {
		return strconv.Itoa(number)
	}
	return nameWithOwner + "#" + strconv.Itoa(number)
}

func (g *GitHubIssues) Children(ctx context.Context, parentKey string) (model.Task, []model.Child, error) {
	_, n, err := g.issuePath(parentKey)
	if err != nil {
		return model.Task{}, nil, err
	}
	var parent model.Task
	var out []model.Child
	var after any
	for page := 0; page < maxPages; page++ {
		var data struct {
			Repository *struct {
				Issue *struct {
					ghGQLIssue
					SubIssues struct {
						PageInfo struct {
							HasNextPage bool   `json:"hasNextPage"`
							EndCursor   string `json:"endCursor"`
						} `json:"pageInfo"`
						Nodes []ghGQLIssue `json:"nodes"`
					} `json:"subIssues"`
				} `json:"issue"`
			} `json:"repository"`
		}
		vars := map[string]any{"owner": g.cfg.Owner, "repo": g.cfg.Repo, "number": n, "after": after}
		if err := g.api.GraphQL(ctx, ghChildrenQuery, vars, &data); err != nil {
			return model.Task{}, nil, fmt.Errorf("github_issues: sub-issues of #%d: %w", n, err)
		}
		if data.Repository == nil || data.Repository.Issue == nil {
			return model.Task{}, nil, fmt.Errorf("github_issues: issue #%d not found", n)
		}
		is := data.Repository.Issue
		parent = g.gqlTask(is.ghGQLIssue)
		for _, c := range is.SubIssues.Nodes {
			if g.ghKey(c.Repository.NameWithOwner, c.Number) != strconv.Itoa(c.Number) {
				continue
			}
			ch := model.Child{Task: g.gqlTask(c), Closed: strings.EqualFold(c.State, "closed")}
			for _, b := range c.BlockedBy.Nodes {
				ch.BlockedBy = append(ch.BlockedBy, model.Blocker{
					Key: g.ghKey(b.Repository.NameWithOwner, b.Number), Closed: strings.EqualFold(b.State, "closed")})
			}
			out = append(out, ch)
		}
		if !is.SubIssues.PageInfo.HasNextPage {
			break
		}
		after = is.SubIssues.PageInfo.EndCursor
	}
	return parent, out, nil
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
	if err := g.api.GraphQL(ctx, ghProjectItemsQuery, vars, &data); err != nil {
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
				return g.api.GraphQL(ctx, ghSetStatusMutation, vars, nil)
			}
			names = append(names, o.Name)
		}
		return fmt.Errorf("project #%d Status has no option %q; available: [%s]", projN, optName, strings.Join(names, ", "))
	}
	return fmt.Errorf("issue #%d is not in project #%d (it is in: [%s]); add it to the project first",
		issueNum, projN, strings.Join(inProjects, ", "))
}
