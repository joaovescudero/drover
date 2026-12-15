package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

const (
	jiraPageSize    = 50
	jiraMaxIssues   = 200
	jiraMaxComments = 10
)

var jiraFields = []string{"summary", "description", "status", "labels", "components", "issuetype", "assignee", "priority"}

// Jira is a Jira Cloud (REST v3) tracker.
type Jira struct {
	cfg  config.TrackerConfig
	base string
	api  *apiClient
}

// NewJira builds a Jira Cloud tracker using basic auth (email + API token).
func NewJira(cfg config.TrackerConfig, sec *secrets.Resolver) (*Jira, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("jira: tracker.base_url is required")
	}
	if sec == nil {
		sec = secrets.NewStatic("", nil)
	}
	email, err := sec.Resolve(cfg.Email)
	if err != nil {
		return nil, fmt.Errorf("jira: resolve email: %w", err)
	}
	token, err := sec.Resolve(cfg.Token)
	if err != nil {
		return nil, fmt.Errorf("jira: resolve token: %w", err)
	}
	if email == "" || token == "" {
		return nil, errors.New("jira: tracker.email and tracker.token are required")
	}
	auth := func(r *http.Request) { r.SetBasicAuth(email, token) }
	return &Jira{cfg: cfg, base: base, api: newAPIClient(base, auth, nil)}, nil
}

type jiraNamed struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
}

type jiraIssue struct {
	ID     string `json:"id"`
	Key    string `json:"key"`
	Fields struct {
		Summary     string          `json:"summary"`
		Description json.RawMessage `json:"description"`
		Status      *jiraNamed      `json:"status"`
		Labels      []string        `json:"labels"`
		Components  []jiraNamed     `json:"components"`
		IssueType   *jiraNamed      `json:"issuetype"`
		Assignee    *jiraNamed      `json:"assignee"`
		Priority    *jiraNamed      `json:"priority"`
	} `json:"fields"`
}

func (j *Jira) toTask(is jiraIssue) model.Task {
	f := is.Fields
	t := model.Task{
		Key:         is.Key,
		Title:       f.Summary,
		Description: adfFieldToText(f.Description),
		URL:         j.base + "/browse/" + is.Key,
		Labels:      f.Labels,
	}
	if f.Status != nil {
		t.Status = f.Status.Name
	}
	if f.IssueType != nil {
		t.Type = f.IssueType.Name
	}
	if f.Assignee != nil {
		t.Assignee = f.Assignee.DisplayName
	}
	if f.Priority != nil {
		t.Priority = f.Priority.Name
	}
	for _, c := range f.Components {
		t.Components = append(t.Components, c.Name)
	}
	return t
}

// ListReady runs the configured JQL through /rest/api/3/search/jql,
// following nextPageToken up to jiraMaxIssues results.
func (j *Jira) ListReady(ctx context.Context) ([]model.Task, error) {
	if strings.TrimSpace(j.cfg.Query) == "" {
		return nil, errors.New("jira: tracker.query (JQL) is required")
	}
	var tasks []model.Task
	token := ""
	for len(tasks) < jiraMaxIssues {
		req := map[string]any{
			"jql":        j.cfg.Query,
			"fields":     jiraFields,
			"maxResults": jiraPageSize,
		}
		if token != "" {
			req["nextPageToken"] = token
		}
		var resp struct {
			Issues        []jiraIssue `json:"issues"`
			NextPageToken string      `json:"nextPageToken"`
			IsLast        *bool       `json:"isLast"`
		}
		if err := j.api.do(ctx, http.MethodPost, "/rest/api/3/search/jql", req, &resp); err != nil {
			return nil, fmt.Errorf("jira search: %w", err)
		}
		for _, is := range resp.Issues {
			if len(tasks) >= jiraMaxIssues {
				break
			}
			tasks = append(tasks, j.toTask(is))
		}
		if resp.NextPageToken == "" || (resp.IsLast != nil && *resp.IsLast) || len(resp.Issues) == 0 {
			break
		}
		token = resp.NextPageToken
	}
	return tasks, nil
}

func (j *Jira) issuePath(key string) string {
	return "/rest/api/3/issue/" + url.PathEscape(key)
}

// Get fetches an issue and appends its latest comments to the description.
func (j *Jira) Get(ctx context.Context, key string) (model.Task, error) {
	var is jiraIssue
	path := j.issuePath(key) + "?fields=" + url.QueryEscape(strings.Join(jiraFields, ","))
	if err := j.api.do(ctx, http.MethodGet, path, nil, &is); err != nil {
		return model.Task{}, fmt.Errorf("jira get %s: %w", key, err)
	}
	t := j.toTask(is)
	comments, err := j.comments(ctx, key)
	if err != nil {
		return model.Task{}, err
	}
	if len(comments) > 0 {
		t.Description = strings.TrimSpace(t.Description + "\n\n## Comments\n\n" + strings.Join(comments, "\n\n"))
	}
	return t, nil
}

// comments returns the latest jiraMaxComments comments, oldest first.
func (j *Jira) comments(ctx context.Context, key string) ([]string, error) {
	var resp struct {
		Comments []struct {
			Author  *jiraNamed      `json:"author"`
			Body    json.RawMessage `json:"body"`
			Created string          `json:"created"`
		} `json:"comments"`
	}
	path := fmt.Sprintf("%s/comment?orderBy=-created&maxResults=%d", j.issuePath(key), jiraMaxComments)
	if err := j.api.do(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, fmt.Errorf("jira comments %s: %w", key, err)
	}
	out := make([]string, 0, len(resp.Comments))
	for i := len(resp.Comments) - 1; i >= 0; i-- {
		c := resp.Comments[i]
		author := "unknown"
		if c.Author != nil && c.Author.DisplayName != "" {
			author = c.Author.DisplayName
		}
		header := "**" + author + "**"
		if c.Created != "" {
			header += " (" + c.Created + ")"
		}
		out = append(out, header+":\n"+adfFieldToText(c.Body))
	}
	return out, nil
}

// Transition moves the issue by transition name or target status name
// (case-insensitive). No-op when the issue is already in that status.
func (j *Jira) Transition(ctx context.Context, key, to string) error {
	to = strings.TrimSpace(to)
	if to == "" {
		return errors.New("jira transition: empty target")
	}
	var cur jiraIssue
	if err := j.api.do(ctx, http.MethodGet, j.issuePath(key)+"?fields=status", nil, &cur); err != nil {
		return fmt.Errorf("jira transition %s: %w", key, err)
	}
	if cur.Fields.Status != nil && strings.EqualFold(cur.Fields.Status.Name, to) {
		return nil
	}
	var resp struct {
		Transitions []struct {
			ID   string    `json:"id"`
			Name string    `json:"name"`
			To   jiraNamed `json:"to"`
		} `json:"transitions"`
	}
	if err := j.api.do(ctx, http.MethodGet, j.issuePath(key)+"/transitions", nil, &resp); err != nil {
		return fmt.Errorf("jira transitions %s: %w", key, err)
	}
	id := ""
	for _, t := range resp.Transitions {
		if strings.EqualFold(t.Name, to) {
			id = t.ID
			break
		}
	}
	if id == "" {
		for _, t := range resp.Transitions {
			if strings.EqualFold(t.To.Name, to) {
				id = t.ID
				break
			}
		}
	}
	if id == "" {
		avail := make([]string, 0, len(resp.Transitions))
		for _, t := range resp.Transitions {
			avail = append(avail, fmt.Sprintf("%q -> %q", t.Name, t.To.Name))
		}
		cs := ""
		if cur.Fields.Status != nil {
			cs = cur.Fields.Status.Name
		}
		return fmt.Errorf("jira transition %s: no transition matches %q from status %q; available: [%s]",
			key, to, cs, strings.Join(avail, ", "))
	}
	body := map[string]any{"transition": map[string]string{"id": id}}
	if err := j.api.do(ctx, http.MethodPost, j.issuePath(key)+"/transitions", body, nil); err != nil {
		return fmt.Errorf("jira transition %s: %w", key, err)
	}
	return nil
}

// Comment posts a markdown-ish comment (converted to ADF).
func (j *Jira) Comment(ctx context.Context, key, body string) error {
	req := map[string]any{"body": TextToADF(body)}
	if err := j.api.do(ctx, http.MethodPost, j.issuePath(key)+"/comment", req, nil); err != nil {
		return fmt.Errorf("jira comment %s: %w", key, err)
	}
	return nil
}
