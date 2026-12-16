package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/httpapi"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

var jiraFields = []string{"summary", "description", "status", "labels", "components", "issuetype", "assignee", "priority"}

type Jira struct {
	cfg  config.TrackerConfig
	base string
	api  *httpapi.Client
}

func newJira(cfg config.TrackerConfig, sec *secrets.Resolver) (*Jira, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("jira: tracker.base_url is required")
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
	return &Jira{cfg: cfg, base: base, api: httpapi.New(base, httpapi.Options{Auth: auth})}, nil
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

type searchPage struct {
	Issues        []json.RawMessage `json:"issues"`
	NextPageToken string            `json:"nextPageToken"`
	IsLast        *bool             `json:"isLast"`
}

func (j *Jira) search(ctx context.Context, jql string, fields []string, each func(searchPage) bool) error {
	token := ""
	for page := 0; page < maxPages; page++ {
		req := map[string]any{"jql": jql, "fields": fields, "maxResults": pageSize}
		if token != "" {
			req["nextPageToken"] = token
		}
		var resp searchPage
		if _, err := j.api.Do(ctx, http.MethodPost, "/rest/api/3/search/jql", req, &resp); err != nil {
			return err
		}
		if !each(resp) || resp.NextPageToken == "" || (resp.IsLast != nil && *resp.IsLast) || len(resp.Issues) == 0 {
			return nil
		}
		token = resp.NextPageToken
	}
	return nil
}

func (j *Jira) ListReady(ctx context.Context) ([]model.Task, error) {
	if strings.TrimSpace(j.cfg.Query) == "" {
		return nil, errors.New("jira: tracker.query (JQL) is required")
	}
	var tasks []model.Task
	var decodeErr error
	err := j.search(ctx, j.cfg.Query, jiraFields, func(p searchPage) bool {
		for _, raw := range p.Issues {
			if len(tasks) >= maxIssues {
				return false
			}
			var is jiraIssue
			if decodeErr = json.Unmarshal(raw, &is); decodeErr != nil {
				return false
			}
			tasks = append(tasks, j.toTask(is))
		}
		return len(tasks) < maxIssues
	})
	if err = errors.Join(err, decodeErr); err != nil {
		return nil, fmt.Errorf("jira search: %w", err)
	}
	return tasks, nil
}

func (j *Jira) issuePath(key string) string {
	return "/rest/api/3/issue/" + url.PathEscape(key)
}

func (j *Jira) Get(ctx context.Context, key string) (model.Task, error) {
	var is jiraIssue
	path := j.issuePath(key) + "?fields=" + url.QueryEscape(strings.Join(jiraFields, ","))
	if _, err := j.api.Do(ctx, http.MethodGet, path, nil, &is); err != nil {
		return model.Task{}, fmt.Errorf("jira get %s: %w", key, err)
	}
	t := j.toTask(is)
	comments, err := j.comments(ctx, key)
	if err != nil {
		return model.Task{}, err
	}
	t.Description = withComments(t.Description, comments)
	return t, nil
}

func (j *Jira) comments(ctx context.Context, key string) ([]string, error) {
	var resp struct {
		Comments []struct {
			Author  *jiraNamed      `json:"author"`
			Body    json.RawMessage `json:"body"`
			Created string          `json:"created"`
		} `json:"comments"`
	}
	path := fmt.Sprintf("%s/comment?orderBy=-created&maxResults=%d", j.issuePath(key), maxComments)
	if _, err := j.api.Do(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, fmt.Errorf("jira comments %s: %w", key, err)
	}
	out := make([]string, 0, len(resp.Comments))
	for i := len(resp.Comments) - 1; i >= 0; i-- {
		c := resp.Comments[i]
		author := "unknown"
		if c.Author != nil && c.Author.DisplayName != "" {
			author = c.Author.DisplayName
		}
		out = append(out, comment(author, c.Created, adfFieldToText(c.Body)))
	}
	return out, nil
}

func (j *Jira) Transition(ctx context.Context, key, to string) error {
	to = strings.TrimSpace(to)
	if to == "" {
		return errors.New("jira transition: empty target")
	}
	var cur jiraIssue
	if _, err := j.api.Do(ctx, http.MethodGet, j.issuePath(key)+"?fields=status", nil, &cur); err != nil {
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
	if _, err := j.api.Do(ctx, http.MethodGet, j.issuePath(key)+"/transitions", nil, &resp); err != nil {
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
	if _, err := j.api.Do(ctx, http.MethodPost, j.issuePath(key)+"/transitions", body, nil); err != nil {
		return fmt.Errorf("jira transition %s: %w", key, err)
	}
	return nil
}

func (j *Jira) Comment(ctx context.Context, key, body string) error {
	req := map[string]any{"body": textToADF(body)}
	if _, err := j.api.Do(ctx, http.MethodPost, j.issuePath(key)+"/comment", req, nil); err != nil {
		return fmt.Errorf("jira comment %s: %w", key, err)
	}
	return nil
}

func (j *Jira) Create(ctx context.Context, d model.TaskDraft) (model.Task, error) {
	c := j.cfg.Create
	if c.ProjectKey == "" {
		return model.Task{}, fmt.Errorf("jira create: tracker.create.project_key is required")
	}
	issueType := c.IssueType
	if issueType == "" {
		issueType = "Task"
	}
	fields := map[string]any{
		"project":     map[string]string{"key": c.ProjectKey},
		"summary":     d.Title,
		"issuetype":   map[string]string{"name": issueType},
		"description": textToADF(d.Description),
	}
	if len(d.Labels) > 0 {
		fields["labels"] = d.Labels
	}
	if c.Assignee != "" {
		if id, err := j.accountID(ctx, c.Assignee); err != nil {
			d.Warnf("jira create: issue left unassigned: %v", err)
		} else {
			fields["assignee"] = map[string]string{"accountId": id}
		}
	}
	var created struct {
		Key string `json:"key"`
	}
	if _, err := j.api.Do(ctx, http.MethodPost, "/rest/api/3/issue", map[string]any{"fields": fields}, &created); err != nil {
		return model.Task{}, fmt.Errorf("jira create: %w", err)
	}
	j.uploadAttachments(ctx, created.Key, d)
	t, err := j.Get(ctx, created.Key)
	if err != nil {
		d.Warnf("jira create: read back %s: %v", created.Key, err)
		return model.Task{Key: created.Key, Title: d.Title, Description: d.Description, URL: j.base + "/browse/" + created.Key}, nil
	}
	return t, nil
}

func (j *Jira) accountID(ctx context.Context, who string) (string, error) {
	if who != "@me" {
		return who, nil
	}
	var me struct {
		AccountID string `json:"accountId"`
	}
	if _, err := j.api.Do(ctx, http.MethodGet, "/rest/api/3/myself", nil, &me); err != nil {
		return "", fmt.Errorf("resolve @me: %w", err)
	}
	if me.AccountID == "" {
		return "", errors.New("resolve @me: no account id")
	}
	return me.AccountID, nil
}

func (j *Jira) uploadAttachments(ctx context.Context, key string, d model.TaskDraft) {
	seen := map[string]bool{}
	n := 0
	for _, a := range d.Attachments {
		if seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		n++
		name := a.Name
		if name == "" {
			name = fmt.Sprintf("image-%d%s", n, filepath.Ext(a.Path))
		}
		err := j.api.Upload(ctx, j.issuePath(key)+"/attachments", "file", name, a.Mime, a.Path,
			map[string]string{"X-Atlassian-Token": "no-check"}, nil)
		if err != nil {
			d.Warnf("jira %s: could not attach %s (%s): %v", key, name, a.ID, err)
		}
	}
}

func (j *Jira) Update(ctx context.Context, key string, u model.TaskUpdate) error {
	fields := map[string]any{}
	if u.Title != nil {
		fields["summary"] = *u.Title
	}
	if u.Description != nil {
		fields["description"] = textToADF(*u.Description)
	}
	if len(fields) == 0 {
		return nil
	}
	if _, err := j.api.Do(ctx, http.MethodPut, j.issuePath(key), map[string]any{"fields": fields}, nil); err != nil {
		return fmt.Errorf("jira update %s: %w", key, err)
	}
	return nil
}

func (j *Jira) Children(ctx context.Context, parentKey string) (model.Task, []model.Child, error) {
	parent, err := j.Get(ctx, parentKey)
	if err != nil {
		return model.Task{}, nil, err
	}
	fields := append(append([]string{}, jiraFields...), "issuelinks")
	var out []model.Child
	var decodeErr error
	err = j.search(ctx, fmt.Sprintf("parent = %q ORDER BY rank ASC", parentKey), fields, func(p searchPage) bool {
		for _, raw := range p.Issues {
			var is jiraIssue
			var rel jiraRelations
			if decodeErr = errors.Join(json.Unmarshal(raw, &is), json.Unmarshal(raw, &rel)); decodeErr != nil {
				return false
			}
			ch := model.Child{Task: j.toTask(is), Closed: rel.Fields.Status.done()}
			for _, l := range rel.Fields.IssueLinks {
				if l.InwardIssue == nil || !isBlocksLink(l.Type.Name, l.Type.Inward) {
					continue
				}
				ch.BlockedBy = append(ch.BlockedBy, model.Blocker{Key: l.InwardIssue.Key, Closed: l.InwardIssue.Fields.Status.done()})
			}
			out = append(out, ch)
		}
		return true
	})
	if err = errors.Join(err, decodeErr); err != nil {
		return model.Task{}, nil, fmt.Errorf("jira: children of %s: %w", parentKey, err)
	}
	return parent, out, nil
}

type jiraStatusCat struct {
	StatusCategory struct {
		Key string `json:"key"`
	} `json:"statusCategory"`
}

func (s *jiraStatusCat) done() bool { return s != nil && s.StatusCategory.Key == "done" }

type jiraRelations struct {
	Fields struct {
		Status     *jiraStatusCat `json:"status"`
		IssueLinks []struct {
			Type struct {
				Name   string `json:"name"`
				Inward string `json:"inward"`
			} `json:"type"`
			InwardIssue *struct {
				Key    string `json:"key"`
				Fields struct {
					Status *jiraStatusCat `json:"status"`
				} `json:"fields"`
			} `json:"inwardIssue"`
		} `json:"issuelinks"`
	} `json:"fields"`
}

func isBlocksLink(name, inward string) bool {
	return strings.EqualFold(name, "Blocks") || strings.Contains(strings.ToLower(inward), "blocked by")
}
