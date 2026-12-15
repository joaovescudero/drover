package tracker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/joaovescudero/drover/internal/model"
)

// Relations is implemented by trackers that can read a parent task's
// sub-tasks and what blocks each one. Queues are built on it.
type Relations interface {
	// Children returns the parent task and its sub-tasks in the tracker's
	// order, each with its blockers ("blocked by") and whether it is done.
	Children(ctx context.Context, parentKey string) (model.Task, []model.Child, error)
}

// AsRelations returns t's Relations, looking through Guard.
func AsRelations(t Tracker) (Relations, bool) {
	if g, ok := t.(*guarded); ok {
		t = g.Tracker
	}
	r, ok := t.(Relations)
	return r, ok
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

// ghKey is the task key of an issue: its number in the tracker's repo,
// owner/repo#number elsewhere.
func (g *GitHubIssues) ghKey(nameWithOwner string, number int) string {
	if nameWithOwner == "" || strings.EqualFold(nameWithOwner, g.cfg.Owner+"/"+g.cfg.Repo) {
		return strconv.Itoa(number)
	}
	return nameWithOwner + "#" + strconv.Itoa(number)
}

// Children reads the parent's sub-issues and their "blocked by" issues
// (GitHub issue dependencies). Sub-issues in other repositories are left
// out: a run of this project can only work on its tracker's issues.
func (g *GitHubIssues) Children(ctx context.Context, parentKey string) (model.Task, []model.Child, error) {
	_, n, err := g.issuePath(parentKey)
	if err != nil {
		return model.Task{}, nil, err
	}
	var parent model.Task
	var out []model.Child
	var after any
	for page := 0; page < 10; page++ {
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
		if err := g.graphql(ctx, ghChildrenQuery, vars, &data); err != nil {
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

// Children reads the parent's child issues (JQL `parent = KEY`) and their
// "is blocked by" links. An issue counts as done when its status category
// is Done.
func (j *Jira) Children(ctx context.Context, parentKey string) (model.Task, []model.Child, error) {
	parent, err := j.Get(ctx, parentKey)
	if err != nil {
		return model.Task{}, nil, err
	}
	fields := append(append([]string{}, jiraFields...), "issuelinks")
	var out []model.Child
	token := ""
	for page := 0; page < 10; page++ {
		req := map[string]any{
			"jql":        fmt.Sprintf("parent = %q ORDER BY rank ASC", parentKey),
			"fields":     fields,
			"maxResults": jiraPageSize,
		}
		if token != "" {
			req["nextPageToken"] = token
		}
		var resp struct {
			Issues        []json.RawMessage `json:"issues"`
			NextPageToken string            `json:"nextPageToken"`
			IsLast        *bool             `json:"isLast"`
		}
		if err := j.api.do(ctx, http.MethodPost, "/rest/api/3/search/jql", req, &resp); err != nil {
			return model.Task{}, nil, fmt.Errorf("jira: children of %s: %w", parentKey, err)
		}
		for _, raw := range resp.Issues {
			var is jiraIssue
			var rel jiraRelations
			if err := json.Unmarshal(raw, &is); err != nil {
				return model.Task{}, nil, fmt.Errorf("jira: children of %s: %w", parentKey, err)
			}
			if err := json.Unmarshal(raw, &rel); err != nil {
				return model.Task{}, nil, fmt.Errorf("jira: children of %s: %w", parentKey, err)
			}
			ch := model.Child{Task: j.toTask(is), Closed: rel.Fields.Status.done()}
			for _, l := range rel.Fields.IssueLinks {
				// "X is blocked by Y": the link on X carries Y as inwardIssue.
				if l.InwardIssue == nil || !isBlocksLink(l.Type.Name, l.Type.Inward) {
					continue
				}
				ch.BlockedBy = append(ch.BlockedBy, model.Blocker{Key: l.InwardIssue.Key, Closed: l.InwardIssue.Fields.Status.done()})
			}
			out = append(out, ch)
		}
		if resp.NextPageToken == "" || (resp.IsLast != nil && *resp.IsLast) || len(resp.Issues) == 0 {
			break
		}
		token = resp.NextPageToken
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
