package tracker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
)

func mustJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Fatal(err)
	}
}

func TestADFToText(t *testing.T) {
	doc := `{"type":"doc","version":1,"content":[
	 {"type":"heading","attrs":{"level":2},"content":[{"type":"text","text":"Goal"}]},
	 {"type":"paragraph","content":[
	   {"type":"text","text":"Call "},
	   {"type":"text","text":"foo()","marks":[{"type":"code"}]},
	   {"type":"text","text":" see "},
	   {"type":"text","text":"docs","marks":[{"type":"link","attrs":{"href":"https://x.dev"}}]},
	   {"type":"hardBreak"},
	   {"type":"mention","attrs":{"id":"abc","text":"@Ana"}},
	   {"type":"text","text":" "},
	   {"type":"inlineCard","attrs":{"url":"https://card.dev"}}
	 ]},
	 {"type":"bulletList","content":[
	   {"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"one"}]},
	     {"type":"orderedList","content":[{"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"nested"}]}]}]}]},
	   {"type":"listItem","content":[{"type":"paragraph","content":[{"type":"text","text":"two"}]}]}
	 ]},
	 {"type":"codeBlock","attrs":{"language":"go"},"content":[{"type":"text","text":"x := 1"}]},
	 {"type":"mediaSingle","content":[{"type":"media","attrs":{"id":"m"}}]},
	 {"type":"table","content":[
	   {"type":"tableRow","content":[{"type":"tableHeader","content":[{"type":"paragraph","content":[{"type":"text","text":"A"}]}]},{"type":"tableHeader","content":[{"type":"paragraph","content":[{"type":"text","text":"B"}]}]}]},
	   {"type":"tableRow","content":[{"type":"tableCell","content":[{"type":"paragraph","content":[{"type":"text","text":"1"}]}]},{"type":"tableCell","content":[{"type":"paragraph","content":[{"type":"text","text":"2"}]}]}]}
	 ]}
	]}`
	got := adfFieldToText(json.RawMessage(doc))
	want := strings.Join([]string{
		"## Goal",
		"",
		"Call `foo()` see [docs](https://x.dev)",
		"@Ana https://card.dev",
		"",
		"- one",
		"  1. nested",
		"- two",
		"",
		"```go",
		"x := 1",
		"```",
		"",
		"[attachment]",
		"",
		"| A | B |",
		"| --- | --- |",
		"| 1 | 2 |",
	}, "\n")
	if got != want {
		t.Fatalf("ADF text mismatch\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	if adfFieldToText(json.RawMessage(`null`)) != "" {
		t.Fatal("null should be empty")
	}
	if adfFieldToText(json.RawMessage(`"plain"`)) != "plain" {
		t.Fatal("string field should pass through")
	}
}

func TestTextToADFRoundTrip(t *testing.T) {
	in := "Hello\nworld\n\n- a\n- b\n\n```sh\nmake test\n```\n\nDone https://x.dev"
	doc := textToADF(in)
	types := []string{}
	for _, c := range doc.Content {
		types = append(types, c.Type)
	}
	if strings.Join(types, ",") != "paragraph,bulletList,codeBlock,paragraph" {
		t.Fatalf("unexpected block types %v", types)
	}
	got := adfToText(doc)
	want := "Hello\nworld\n\n- a\n- b\n\n```sh\nmake test\n```\n\nDone https://x.dev"
	if got != want {
		t.Fatalf("round trip mismatch\n%s\n---\n%s", got, want)
	}
}

func newTestJira(t *testing.T, url string, query string) *Jira {
	t.Helper()
	sec := secrets.NewStatic("p", map[string]string{"JIRA_TOKEN": "s3cr3t-token"})
	j, err := newJira(config.TrackerConfig{Type: "jira", BaseURL: url, Email: "me@x.dev", Token: "secret:JIRA_TOKEN", Query: query}, sec)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestJiraListReadyPagination(t *testing.T) {
	var calls []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/rest/api/3/search/jql" {
			http.NotFound(w, r)
			return
		}
		if u, p, ok := r.BasicAuth(); !ok || u != "me@x.dev" || p != "s3cr3t-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls = append(calls, body)
		issue := func(k string) map[string]any {
			return map[string]any{"key": k, "fields": map[string]any{
				"summary":     "S " + k,
				"description": map[string]any{"type": "doc", "version": 1, "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "desc " + k}}}}},
				"status":      map[string]any{"name": "To Do"},
				"labels":      []string{"ai"},
				"components":  []any{map[string]any{"name": "api"}},
				"issuetype":   map[string]any{"name": "Story"},
				"assignee":    map[string]any{"displayName": "Ana"},
				"priority":    map[string]any{"name": "High"},
			}}
		}
		switch body["nextPageToken"] {
		case nil:
			mustJSON(t, w, map[string]any{"issues": []any{issue("P-1"), issue("P-2")}, "nextPageToken": "tok2"})
		case "tok2":
			mustJSON(t, w, map[string]any{"issues": []any{issue("P-3")}, "isLast": true})
		default:
			t.Errorf("unexpected token %v", body["nextPageToken"])
		}
	}))
	defer srv.Close()

	tasks, err := newTestJira(t, srv.URL, "project = P").ListReady(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || calls[0]["jql"] != "project = P" {
		t.Fatalf("calls = %v", calls)
	}
	if len(tasks) != 3 || tasks[2].Key != "P-3" {
		t.Fatalf("tasks = %+v", tasks)
	}
	tk := tasks[0]
	if tk.Title != "S P-1" || tk.Description != "desc P-1" || tk.URL != srv.URL+"/browse/P-1" ||
		tk.Status != "To Do" || tk.Type != "Story" || tk.Assignee != "Ana" || tk.Priority != "High" ||
		len(tk.Components) != 1 || tk.Components[0] != "api" || len(tk.Labels) != 1 {
		t.Fatalf("bad mapping %+v", tk)
	}
}

func TestJiraGetAppendsComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/3/issue/P-1":
			mustJSON(t, w, map[string]any{"key": "P-1", "fields": map[string]any{"summary": "S", "description": "body", "status": map[string]any{"name": "To Do"}}})
		case "/rest/api/3/issue/P-1/comment":
			if r.URL.Query().Get("orderBy") != "-created" {
				t.Errorf("orderBy = %q", r.URL.RawQuery)
			}
			mustJSON(t, w, map[string]any{"comments": []any{
				map[string]any{"author": map[string]any{"displayName": "Bob"}, "body": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "newest"}}}}}},
				map[string]any{"author": map[string]any{"displayName": "Ana"}, "body": map[string]any{"type": "doc", "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "oldest"}}}}}},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	tk, err := newTestJira(t, srv.URL, "").Get(context.Background(), "P-1")
	if err != nil {
		t.Fatal(err)
	}
	d := tk.Description
	if !strings.HasPrefix(d, "body\n\n## Comments") || strings.Index(d, "oldest") > strings.Index(d, "newest") || !strings.Contains(d, "**Ana**:\noldest") {
		t.Fatalf("description = %q", d)
	}
}

func jiraTransitionServer(t *testing.T, current string, posted *[]string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/P-1":
			mustJSON(t, w, map[string]any{"key": "P-1", "fields": map[string]any{"status": map[string]any{"name": current}}})
		case r.Method == http.MethodGet && r.URL.Path == "/rest/api/3/issue/P-1/transitions":
			mustJSON(t, w, map[string]any{"transitions": []any{
				map[string]any{"id": "11", "name": "Start work", "to": map[string]any{"name": "In Progress"}},
				map[string]any{"id": "21", "name": "Send to review", "to": map[string]any{"name": "Code Review"}},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/rest/api/3/issue/P-1/transitions":
			var body struct {
				Transition struct{ ID string } `json:"transition"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			*posted = append(*posted, body.Transition.ID)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestJiraTransition(t *testing.T) {
	ctx := context.Background()
	var posted []string
	srv := jiraTransitionServer(t, "To Do", &posted)
	defer srv.Close()
	j := newTestJira(t, srv.URL, "")

	if err := j.Transition(ctx, "P-1", "code review"); err != nil {
		t.Fatal(err)
	}
	if err := j.Transition(ctx, "P-1", "START WORK"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(posted, ",") != "21,11" {
		t.Fatalf("posted = %v", posted)
	}
	err := j.Transition(ctx, "P-1", "Done")
	if err == nil || !strings.Contains(err.Error(), `"Start work" -> "In Progress"`) {
		t.Fatalf("want error listing transitions, got %v", err)
	}
	if strings.Contains(err.Error(), "s3cr3t") {
		t.Fatal("token leaked")
	}

	var posted2 []string
	srv2 := jiraTransitionServer(t, "In Progress", &posted2)
	defer srv2.Close()
	if err := newTestJira(t, srv2.URL, "").Transition(ctx, "P-1", "in progress"); err != nil {
		t.Fatal(err)
	}
	if len(posted2) != 0 {
		t.Fatalf("expected no-op, posted %v", posted2)
	}
}

func TestJiraCommentADF(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/rest/api/3/issue/P-1/comment" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	if err := newTestJira(t, srv.URL, "").Comment(context.Background(), "P-1", "hi\n\n- x"); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	if !strings.Contains(string(b), `"type":"doc"`) || !strings.Contains(string(b), `"bulletList"`) {
		t.Fatalf("body = %s", b)
	}
}

func TestJiraErrorTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, strings.Repeat("x", 5000))
	}))
	defer srv.Close()
	_, err := newTestJira(t, srv.URL, "q").ListReady(context.Background())
	if err == nil || len(err.Error()) > 700 || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("err = %v", err)
	}
}

func newTestGH(t *testing.T, url, query string) *GitHubIssues {
	t.Helper()
	sec := secrets.NewStatic("p", map[string]string{"GH": "ghp_secret"})
	g, err := newGitHubIssues(config.TrackerConfig{Type: "github_issues", APIURL: url, Owner: "acme", Repo: "app", Token: "secret:GH", Query: query}, sec)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGitHubListReadyExcludesPRs(t *testing.T) {
	var gotQ string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search/issues" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer ghp_secret" || r.Header.Get("User-Agent") != "drover" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		gotQ = r.URL.Query().Get("q")
		mustJSON(t, w, map[string]any{"items": []any{
			map[string]any{"number": 1, "title": "Bug", "body": "b", "html_url": "https://gh/1", "state": "open",
				"labels": []any{map[string]any{"name": "ai"}, map[string]any{"name": "status:In Progress"}}, "assignee": map[string]any{"login": "ana"}},
			map[string]any{"number": 2, "title": "PR", "state": "open", "pull_request": map[string]any{"url": "x"}},
			map[string]any{"number": 3, "title": "Plain", "state": "open"},
		}})
	}))
	defer srv.Close()

	tasks, err := newTestGH(t, srv.URL, "label:ai").ListReady(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gotQ != "repo:acme/app is:issue is:open label:ai" {
		t.Fatalf("q = %q", gotQ)
	}
	if len(tasks) != 2 || tasks[0].Key != "1" || tasks[1].Key != "3" {
		t.Fatalf("tasks = %+v", tasks)
	}
	if tasks[0].Status != "In Progress" || tasks[0].Assignee != "ana" || tasks[0].URL != "https://gh/1" || len(tasks[0].Labels) != 2 {
		t.Fatalf("mapping = %+v", tasks[0])
	}
	if tasks[1].Status != "open" {
		t.Fatalf("status = %q", tasks[1].Status)
	}
}

func TestGitHubGetLastComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app/issues/7":
			mustJSON(t, w, map[string]any{"number": 7, "title": "T", "body": "B", "state": "open", "comments": 12})
		case "/repos/acme/app/issues/7/comments":
			page := r.URL.Query().Get("page")
			var out []any
			start, end := 1, 10
			if page == "2" {
				start, end = 11, 12
			}
			for i := start; i <= end; i++ {
				out = append(out, map[string]any{"user": map[string]any{"login": "u"}, "body": "c" + itoa(i)})
			}
			mustJSON(t, w, out)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	tk, err := newTestGH(t, srv.URL, "").Get(context.Background(), "7")
	if err != nil {
		t.Fatal(err)
	}
	d := tk.Description
	if !strings.HasPrefix(d, "B\n\n## Comments") || strings.Contains(d, ":\nc2\n") || !strings.Contains(d, ":\nc3") || !strings.HasSuffix(d, "c12") {
		t.Fatalf("description = %q", d)
	}
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestGitHubTransitionParsing(t *testing.T) {
	var mu sync.Mutex
	var log []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		log = append(log, r.Method+" "+r.URL.EscapedPath()+" "+strings.TrimSpace(string(b)))
		mu.Unlock()
		mustJSON(t, w, map[string]any{})
	}))
	defer srv.Close()
	g := newTestGH(t, srv.URL, "")

	if err := g.Transition(context.Background(), "5", " label:in progress , -label:todo,,REOPEN "); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`POST /repos/acme/app/issues/5/labels {"labels":["in progress"]}`,
		`DELETE /repos/acme/app/issues/5/labels/todo `,
		`PATCH /repos/acme/app/issues/5 {"state":"open"}`,
	}
	if strings.Join(log, "|") != strings.Join(want, "|") {
		t.Fatalf("log = %q", log)
	}

	for _, bad := range []string{"", " , ", "frobnicate", "label:", "-label: ", "assign:", "project:x:Done", "project:3", "project:0:Done", "project:3: "} {
		log = nil
		if err := g.Transition(context.Background(), "5", bad); err == nil || len(log) != 0 {
			t.Errorf("%q: err=%v requests=%v", bad, err, log)
		}
	}
}

func TestGitHubTransition(t *testing.T) {
	var mu sync.Mutex
	var log []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		log = append(log, r.Method+" "+r.URL.EscapedPath()+" "+strings.TrimSpace(string(b)))
		mu.Unlock()
		switch {
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/labels/missing"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"Label does not exist"}`)
		case r.URL.Path == "/user":
			mustJSON(t, w, map[string]any{"login": "bot"})
		default:
			mustJSON(t, w, map[string]any{})
		}
	}))
	defer srv.Close()
	g := newTestGH(t, srv.URL, "")

	if err := g.Transition(context.Background(), "5", "label:status:in review,-label:missing,-label:todo,close,assign:@me"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`POST /repos/acme/app/issues/5/labels {"labels":["status:in review"]}`,
		`DELETE /repos/acme/app/issues/5/labels/missing `,
		`DELETE /repos/acme/app/issues/5/labels/todo `,
		`PATCH /repos/acme/app/issues/5 {"state":"closed"}`,
		`GET /user `,
		`POST /repos/acme/app/issues/5/assignees {"assignees":["bot"]}`,
	}
	if len(log) != len(want) {
		t.Fatalf("log = %q", log)
	}
	for i := range want {
		if strings.TrimSpace(log[i]) != strings.TrimSpace(want[i]) {
			t.Errorf("call %d = %q, want %q", i, log[i], want[i])
		}
	}

	for _, bad := range []string{"close,explode", "", "label:", "project:x:Done", "project:3"} {
		log = nil
		if err := g.Transition(context.Background(), "5", bad); err == nil || len(log) != 0 {
			t.Errorf("%q: err=%v log=%v", bad, err, log)
		}
	}
}

func TestGitHubProjectStatus(t *testing.T) {
	var mutation map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.HasPrefix(strings.TrimSpace(req.Query), "mutation") {
			mutation = req.Variables
			mustJSON(t, w, map[string]any{"data": map[string]any{"updateProjectV2ItemFieldValue": map[string]any{"projectV2Item": map[string]any{"id": "ITEM"}}}})
			return
		}
		mustJSON(t, w, map[string]any{"data": map[string]any{"repository": map[string]any{"issue": map[string]any{"projectItems": map[string]any{"nodes": []any{
			map[string]any{"id": "ITEM", "project": map[string]any{"id": "PROJ", "number": 3, "title": "Board",
				"field": map[string]any{"id": "FIELD", "name": "Status", "options": []any{
					map[string]any{"id": "o1", "name": "Todo"}, map[string]any{"id": "o2", "name": "In Review"}}}}},
		}}}}}})
	}))
	defer srv.Close()
	g := newTestGH(t, srv.URL, "")
	if err := g.Transition(context.Background(), "5", "project:3:in review"); err != nil {
		t.Fatal(err)
	}
	if mutation["option"] != "o2" || mutation["item"] != "ITEM" || mutation["field"] != "FIELD" || mutation["project"] != "PROJ" {
		t.Fatalf("mutation vars = %v", mutation)
	}
	if err := g.Transition(context.Background(), "5", "project:9:Todo"); err == nil || !strings.Contains(err.Error(), "not in project #9") {
		t.Fatalf("err = %v", err)
	}
	if err := g.Transition(context.Background(), "5", "project:3:Nope"); err == nil || !strings.Contains(err.Error(), "available") {
		t.Fatalf("err = %v", err)
	}
}
