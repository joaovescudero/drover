package vcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/httpapi"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

const testToken = "ghp_supersecrettoken123"

func newTestGitHub(t *testing.T, h http.Handler) (*GitHub, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "bad auth", http.StatusUnauthorized)
			return
		}
		if r.Header.Get("User-Agent") != "drover" {
			http.Error(w, "bad ua", http.StatusBadRequest)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	sec := secrets.NewStatic("p", map[string]string{"GH": testToken})
	g, err := newGitHub(config.RepoConfig{Name: "r", Type: "github", Owner: "acme", Repo: "app", Token: "secret:GH", APIURL: srv.URL, BaseBranch: "main"}, sec)
	if err != nil {
		t.Fatal(err)
	}
	return g, srv
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func TestGitHubCloneAndCreds(t *testing.T) {
	sec := secrets.NewStatic("p", map[string]string{"GH": testToken})
	g, err := newGitHub(config.RepoConfig{Owner: "acme", Repo: "app", Token: "secret:GH"}, sec)
	if err != nil {
		t.Fatal(err)
	}
	if got := g.CloneURL(); got != "https://github.com/acme/app.git" {
		t.Errorf("CloneURL = %s", got)
	}
	if u, p := g.GitCredentials(); u != "x-access-token" || p != testToken {
		t.Errorf("creds = %s", u)
	}
	ghes, err := newGitHub(config.RepoConfig{Owner: "acme", Repo: "app", Token: "secret:GH", APIURL: "https://ghe.corp.io/api/v3/", GitUser: "bot"}, sec)
	if err != nil {
		t.Fatal(err)
	}
	if ghes.CloneURL() != "https://ghe.corp.io/acme/app.git" {
		t.Errorf("ghes clone=%s", ghes.CloneURL())
	}
	if u, _ := ghes.GitCredentials(); u != "bot" {
		t.Errorf("git user = %s", u)
	}
}

func TestGitHubChecksAggregation(t *testing.T) {
	type run = map[string]any
	cases := []struct {
		name     string
		runs     []run
		statuses []map[string]string
		want     string
	}{
		{"none", nil, nil, model.CheckNone},
		{"success", []run{{"name": "build", "status": "completed", "conclusion": "success"}, {"name": "lint", "status": "completed", "conclusion": "skipped"}},
			[]map[string]string{{"context": "ci/legacy", "state": "success"}}, model.CheckSuccess},
		{"pending run", []run{{"name": "build", "status": "in_progress"}, {"name": "lint", "status": "completed", "conclusion": "success"}}, nil, model.CheckPending},
		{"pending status", []run{{"name": "build", "status": "completed", "conclusion": "success"}},
			[]map[string]string{{"context": "ci/legacy", "state": "pending"}}, model.CheckPending},
		{"failure wins over pending", []run{{"name": "build", "status": "in_progress"}, {"name": "test", "status": "completed", "conclusion": "timed_out"}}, nil, model.CheckFailure},
		{"rerun supersedes failure", []run{
			{"id": 9, "name": "title", "status": "completed", "conclusion": "success", "app": map[string]string{"slug": "github-actions"}},
			{"id": 3, "name": "title", "status": "completed", "conclusion": "failure", "app": map[string]string{"slug": "github-actions"}},
			{"id": 4, "name": "test", "status": "completed", "conclusion": "success", "app": map[string]string{"slug": "github-actions"}}}, nil, model.CheckSuccess},
		{"rerun in progress", []run{
			{"id": 3, "name": "test", "status": "completed", "conclusion": "failure"},
			{"id": 8, "name": "test", "status": "in_progress"}}, nil, model.CheckPending},
		{"same name other app still counts", []run{
			{"id": 9, "name": "test", "status": "completed", "conclusion": "success", "app": map[string]string{"slug": "github-actions"}},
			{"id": 3, "name": "test", "status": "completed", "conclusion": "failure", "app": map[string]string{"slug": "circleci"}}}, nil, model.CheckFailure},
		{"status error", []run{{"name": "build", "status": "completed", "conclusion": "success"}},
			[]map[string]string{{"context": "ci/legacy", "state": "error", "description": "boom"}}, model.CheckFailure},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g, _ := newTestGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/acme/app/commits/abc/check-runs":
					writeJSON(w, map[string]any{"total_count": len(tc.runs), "check_runs": append([]run{}, tc.runs...)})
				case "/repos/acme/app/commits/abc/status":
					st := append([]map[string]string{}, tc.statuses...)
					writeJSON(w, map[string]any{"state": "x", "statuses": st})
				default:
					http.NotFound(w, r)
				}
			}))
			cs, err := g.Checks(context.Background(), &model.PullRequest{ID: "1", Number: 1, HeadSHA: "abc"})
			if err != nil {
				t.Fatal(err)
			}
			if cs.State != tc.want {
				t.Errorf("state = %s, want %s (%+v)", cs.State, tc.want, cs.Checks)
			}
		})
	}
}

func TestGitHubChecksPaginationAndLogTail(t *testing.T) {
	var logs int32
	var srvURL string
	g, srv := newTestGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app/commits/abc/check-runs":
			if r.URL.Query().Get("page") == "2" {
				writeJSON(w, map[string]any{"check_runs": []map[string]any{{
					"id": 77, "name": "test", "status": "completed", "conclusion": "failure",
					"details_url": "https://github.com/acme/app/actions/runs/5/job/99",
					"app":         map[string]string{"slug": "github-actions"},
					"output":      map[string]string{"title": "1 failing", "summary": "TestFoo failed"},
				}}})
				return
			}
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/app/commits/abc/check-runs?per_page=100&page=2>; rel="next", <x>; rel="last"`, srvURL))
			writeJSON(w, map[string]any{"check_runs": []map[string]any{{"id": 1, "name": "build", "status": "completed", "conclusion": "success"}}})
		case "/repos/acme/app/commits/abc/status":
			writeJSON(w, map[string]any{"statuses": []any{}})
		case "/repos/acme/app/actions/jobs/99/logs":
			atomic.AddInt32(&logs, 1)
			var b strings.Builder
			for i := 0; i < 300; i++ {
				fmt.Fprintf(&b, "2024-01-02T03:04:05.1234567Z line %d\n", i)
			}
			io.WriteString(w, b.String())
		default:
			http.NotFound(w, r)
		}
	}))
	srvURL = srv.URL
	for i := 0; i < 2; i++ {
		cs, err := g.Checks(context.Background(), &model.PullRequest{Number: 1, HeadSHA: "abc"})
		if err != nil {
			t.Fatal(err)
		}
		if cs.State != model.CheckFailure || len(cs.Checks) != 2 {
			t.Fatalf("got %+v", cs)
		}
		s := cs.Checks[1].Summary
		if !strings.HasPrefix(s, "1 failing\nTestFoo failed") || !strings.Contains(s, "line 299") || strings.Contains(s, "line 149\n") || strings.Contains(s, "2024-01-02T") {
			t.Fatalf("summary = %q", s)
		}
	}
	if logs != 1 {
		t.Errorf("log fetched %d times, want 1 (cached)", logs)
	}
}

func TestGitHubETagAndErrors(t *testing.T) {
	var hits, notModified int32
	limited := false
	g, _ := newTestGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if limited {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", "2000000000")
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
			return
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			atomic.AddInt32(&notModified, 1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		writeJSON(w, map[string]any{"number": 7, "state": "closed", "merged_at": "2024-01-01T00:00:00Z", "head": map[string]string{"ref": "feat", "sha": "s1"}, "base": map[string]string{"ref": "main"}})
	}))
	for i := 0; i < 2; i++ {
		pr, err := g.GetPR(context.Background(), "7")
		if err != nil {
			t.Fatal(err)
		}
		if pr.State != "merged" || !pr.Merged || pr.HeadSHA != "s1" || pr.ID != "7" {
			t.Fatalf("pr = %+v", pr)
		}
	}
	if notModified != 1 {
		t.Errorf("304s = %d, want 1", notModified)
	}
	limited = true
	_, err := g.GetPR(context.Background(), "8")
	if !httpapi.IsStatus(err, http.StatusForbidden) {
		t.Fatalf("want HTTP 403, got %v", err)
	}
	if strings.Contains(err.Error(), testToken) {
		t.Error("token leaked in error")
	}
}

func TestGitHubOpenPRAlreadyExists(t *testing.T) {
	g, _ := newTestGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/pulls":
			var in map[string]any
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in["head"] != "feat/x" || in["base"] != "main" {
				t.Errorf("payload = %v", in)
			}
			w.WriteHeader(http.StatusUnprocessableEntity)
			io.WriteString(w, `{"message":"Validation Failed","errors":[{"message":"A pull request already exists for acme:feat/x."}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/pulls":
			if r.URL.Query().Get("head") != "acme:feat/x" || r.URL.Query().Get("state") != "open" {
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			writeJSON(w, []map[string]any{{"number": 12, "state": "open", "html_url": "https://x/pull/12", "head": map[string]string{"ref": "feat/x", "sha": "h"}, "base": map[string]string{"ref": "main"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	pr, err := g.OpenPR(context.Background(), model.PROptions{Title: "t", Branch: "feat/x", Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 12 || pr.State != "open" || pr.Branch != "feat/x" {
		t.Errorf("pr = %+v", pr)
	}
}

func TestGitHubCommentsAndReply(t *testing.T) {
	var resolved, replied, issueComment string
	g, _ := newTestGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/graphql":
			var in struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if strings.Contains(in.Query, "resolveReviewThread") {
				resolved = in.Variables["id"].(string)
				writeJSON(w, map[string]any{"data": map[string]any{}})
				return
			}
			if in.Variables["number"] != float64(3) {
				t.Errorf("vars = %v", in.Variables)
			}
			writeJSON(w, map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{"reviewThreads": map[string]any{
				"pageInfo": map[string]any{"hasNextPage": false},
				"nodes": []any{
					map[string]any{"id": "T1", "isResolved": true, "isOutdated": false, "comments": map[string]any{"nodes": []any{
						map[string]any{"databaseId": 101, "author": map[string]any{"login": "coderabbitai"}, "body": "nit", "path": "a.go", "line": 10, "url": "u1", "createdAt": "2024-01-01T00:00:01Z"},
						map[string]any{"databaseId": 102, "author": map[string]any{"login": "dev"}, "body": "ok", "path": "a.go", "line": 10, "url": "u2", "createdAt": "2024-01-01T00:00:05Z"},
					}}},
					map[string]any{"id": "T2", "isResolved": false, "isOutdated": true, "comments": map[string]any{"nodes": []any{
						map[string]any{"databaseId": 201, "author": nil, "body": "old", "path": "b.go", "line": nil, "originalLine": 4, "url": "u3", "createdAt": "2024-01-01T00:00:03Z"},
					}}},
				},
			}}}}})
		case r.URL.Path == "/repos/acme/app/pulls/3/reviews":
			writeJSON(w, []map[string]any{
				{"id": 9, "user": map[string]string{"login": "copilot-pull-request-reviewer[bot]"}, "state": "COMMENTED", "body": "Overview", "submitted_at": "2024-01-01T00:00:02Z"},
				{"id": 10, "user": map[string]string{"login": "dev"}, "state": "APPROVED", "body": "", "submitted_at": "2024-01-01T00:00:06Z"},
			})
		case r.URL.Path == "/repos/acme/app/issues/3/comments" && r.Method == http.MethodGet:
			writeJSON(w, []map[string]any{{"id": 55, "user": map[string]string{"login": "github-actions[bot]"}, "body": "coverage", "created_at": "2024-01-01T00:00:04Z"}})
		case r.URL.Path == "/repos/acme/app/issues/3/comments" && r.Method == http.MethodPost:
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			issueComment = in["body"]
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"id": 1})
		case r.URL.Path == "/repos/acme/app/pulls/3/comments/101/replies":
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			replied = in["body"]
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	pr := &model.PullRequest{ID: "3", Number: 3}
	cs, err := g.Comments(context.Background(), pr)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 5 {
		t.Fatalf("got %d comments: %+v", len(cs), cs)
	}
	wantOrder := []string{"101", "9", "201", "55", "102"}
	for i, id := range wantOrder {
		if cs[i].ID != id {
			t.Errorf("cs[%d].ID = %s, want %s", i, cs[i].ID, id)
		}
	}
	c0 := cs[0]
	if c0.Kind != model.CommentInline || c0.ThreadID != "T1" || !c0.Resolved || c0.Author != "coderabbitai" || c0.Line != 10 || c0.Path != "a.go" {
		t.Errorf("inline = %+v", c0)
	}
	if cs[1].Kind != model.CommentReview || cs[1].Author != "copilot-pull-request-reviewer[bot]" {
		t.Errorf("review = %+v", cs[1])
	}
	if cs[2].Resolved || !cs[2].Outdated || cs[2].Line != 4 {
		t.Errorf("outdated = %+v", cs[2])
	}
	if cs[3].Kind != model.CommentIssue || cs[3].Author != "github-actions[bot]" {
		t.Errorf("issue = %+v", cs[3])
	}

	if err := g.Reply(context.Background(), pr, c0, "fixed", true); err != nil {
		t.Fatal(err)
	}
	if replied != "fixed" || resolved != "T1" {
		t.Errorf("replied=%q resolved=%q", replied, resolved)
	}
	if err := g.Reply(context.Background(), pr, cs[1], "done", true); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(issueComment, "> @copilot-pull-request-reviewer[bot] wrote:\n> Overview\n") || !strings.HasSuffix(issueComment, "done") {
		t.Errorf("issue reply = %q", issueComment)
	}
}

func TestGitHubMerge(t *testing.T) {
	var got map[string]any
	g, _ := newTestGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/repos/acme/app/pulls/4/merge" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeJSON(w, map[string]any{"merged": true})
	}))
	if err := g.Merge(context.Background(), &model.PullRequest{Number: 4, HeadSHA: "h"}, ""); err != nil {
		t.Fatal(err)
	}
	if got["merge_method"] != "squash" || got["sha"] != "h" {
		t.Errorf("payload = %v", got)
	}
	if err := g.Merge(context.Background(), &model.PullRequest{Number: 4}, "octopus"); err == nil {
		t.Error("want error for unknown method")
	}
}

func TestErrorBodyTruncated(t *testing.T) {
	g, _ := newTestGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, strings.Repeat("x", 5000), http.StatusInternalServerError)
	}))
	_, err := g.GetPR(context.Background(), "1")
	if err == nil || len(err.Error()) > 700 || !httpapi.IsStatus(err, 500) {
		t.Fatalf("err = %v", err)
	}
}

func TestGitHubClosePR(t *testing.T) {
	var got map[string]any
	var method, path string
	g, _ := newTestGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		writeJSON(w, map[string]any{"number": 4, "state": "closed"})
	}))
	if err := g.ClosePR(context.Background(), &model.PullRequest{Number: 4}); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPatch || path != "/repos/acme/app/pulls/4" || got["state"] != "closed" {
		t.Errorf("%s %s %v", method, path, got)
	}
}

func TestGitHubPRConflicts(t *testing.T) {
	state := "dirty"
	g, _ := newTestGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"number": 9, "state": "open", "mergeable": state != "dirty", "mergeable_state": state,
			"head": map[string]string{"ref": "feat", "sha": "s1"}, "base": map[string]string{"ref": "main"}})
	}))
	for _, tc := range []struct {
		state string
		want  bool
	}{{"dirty", true}, {"clean", false}, {"blocked", false}, {"unknown", false}} {
		state = tc.state
		pr, err := g.GetPR(context.Background(), "9")
		if err != nil {
			t.Fatal(err)
		}
		if pr.Conflicts != tc.want {
			t.Errorf("mergeable_state=%s: Conflicts=%v, want %v", tc.state, pr.Conflicts, tc.want)
		}
	}
}

func TestGitHubMergeRefusals(t *testing.T) {
	var status int
	var msg string
	g, _ := newTestGitHub(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		writeJSON(w, map[string]any{"message": msg})
	}))
	for _, tc := range []struct {
		status int
		msg    string
		want   error
	}{
		{405, "Pull Request has merge conflicts", ErrMergeConflict},
		{409, "Head branch was modified. Review and try the merge again.", ErrHeadMoved},
		{405, "Repository rule violations found\n\nRequired status check \"ci\" is expected.", ErrChecksExpected},
		{409, "Base branch was modified. Review and try the merge again.", nil},
	} {
		status, msg = tc.status, tc.msg
		err := g.Merge(context.Background(), &model.PullRequest{Number: 4}, "")
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", tc.status)) {
			t.Fatalf("%s: err = %v", tc.msg, err)
		}
		for _, k := range []error{ErrMergeConflict, ErrHeadMoved, ErrChecksExpected} {
			if errors.Is(err, k) != (k == tc.want) {
				t.Errorf("%s: errors.Is(err, %v) wrong", tc.msg, k)
			}
		}
	}
}
