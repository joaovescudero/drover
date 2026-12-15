package tracker

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/joaovescudero/drover/internal/model"
)

func mergeLabels(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range append(append([]string{}, a...), b...) {
		l = strings.TrimSpace(l)
		if l != "" && !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	return out
}

// ---------------------------------------------------------------- Jira

// Create opens a Jira issue in tracker.create.project_key.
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
		"description": TextToADF(d.Description),
	}
	if labels := mergeLabels(c.Labels, d.Labels); len(labels) > 0 {
		fields["labels"] = labels
	}
	switch c.Assignee {
	case "":
	case "@me":
		var me struct {
			AccountID string `json:"accountId"`
		}
		if err := j.api.do(ctx, http.MethodGet, "/rest/api/3/myself", nil, &me); err == nil && me.AccountID != "" {
			fields["assignee"] = map[string]string{"accountId": me.AccountID}
		}
	default:
		fields["assignee"] = map[string]string{"accountId": c.Assignee}
	}
	var created struct {
		Key string `json:"key"`
	}
	if err := j.api.do(ctx, http.MethodPost, "/rest/api/3/issue", map[string]any{"fields": fields}, &created); err != nil {
		return model.Task{}, fmt.Errorf("jira create: %w", err)
	}
	j.uploadAttachments(ctx, created.Key, d)
	t, err := j.Get(ctx, created.Key)
	if err != nil {
		return model.Task{Key: created.Key, Title: d.Title, Description: d.Description, URL: j.base + "/browse/" + created.Key}, nil
	}
	return t, nil
}

// uploadAttachments adds the draft's images to the issue. Failures never
// fail the create: the issue exists and its description keeps the refs.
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
			name = fmt.Sprintf("imagem-%d%s", n, filepath.Ext(a.Path))
		}
		err := j.api.uploadFile(ctx, j.issuePath(key)+"/attachments", "file", name, a.Mime, a.Path,
			map[string]string{"X-Atlassian-Token": "no-check"}, nil)
		if err != nil {
			d.Warnf("jira %s: could not attach %s (%s): %v", key, name, a.ID, err)
		}
	}
}

// Update changes summary and/or description.
func (j *Jira) Update(ctx context.Context, key string, u model.TaskUpdate) error {
	fields := map[string]any{}
	if u.Title != nil {
		fields["summary"] = *u.Title
	}
	if u.Description != nil {
		fields["description"] = TextToADF(*u.Description)
	}
	if len(fields) == 0 {
		return nil
	}
	if err := j.api.do(ctx, http.MethodPut, j.issuePath(key), map[string]any{"fields": fields}, nil); err != nil {
		return fmt.Errorf("jira update %s: %w", key, err)
	}
	return nil
}

// ---------------------------------------------------------------- GitHub Issues

// Create opens a GitHub issue with tracker.create labels/assignee. With
// images, it uses `gh issue create --attach` when available so they render
// inline; otherwise (or if gh fails) the REST API with the textual refs.
func (g *GitHubIssues) Create(ctx context.Context, d model.TaskDraft) (model.Task, error) {
	labels := mergeLabels(g.cfg.Create.Labels, d.Labels)
	if len(d.Attachments) > 0 {
		if t, ok := g.createWithGH(ctx, d, labels, g.cfg.Create.Assignee); ok {
			return t, nil
		}
	}
	body := map[string]any{"title": d.Title, "body": d.Description}
	if len(labels) > 0 {
		body["labels"] = labels
	}
	if a := g.cfg.Create.Assignee; a != "" {
		if a == "@me" {
			var u ghUser
			if err := g.api.do(ctx, http.MethodGet, "/user", nil, &u); err == nil {
				a = u.Login
			}
		}
		if a != "@me" {
			body["assignees"] = []string{a}
		}
	}
	var is ghIssue
	if err := g.api.do(ctx, http.MethodPost, g.repoPath()+"/issues", body, &is); err != nil {
		return model.Task{}, fmt.Errorf("github_issues create: %w", err)
	}
	return ghToTask(is), nil
}

// Update edits the issue title and/or body.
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
	if err := g.api.do(ctx, http.MethodPatch, path, body, nil); err != nil {
		return fmt.Errorf("github_issues update %s: %w", key, err)
	}
	return nil
}
