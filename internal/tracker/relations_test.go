package tracker

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
)

func TestGitHubChildren(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			t.Errorf("path = %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "subIssues") || !strings.Contains(string(body), `"number":100`) {
			t.Errorf("query = %s", body)
		}
		w.Write([]byte(`{"data":{"repository":{"issue":{"number":100,"title":"Parent","url":"https://gh/100","state":"OPEN",
		  "labels":{"nodes":[]},
		  "subIssues":{"pageInfo":{"hasNextPage":false},"nodes":[
		    {"number":101,"title":"A1","body":"do a1","url":"https://gh/101","state":"CLOSED","repository":{"nameWithOwner":"acme/app"},
		     "labels":{"nodes":[{"name":"ai"}]},"assignees":{"nodes":[]},"blockedBy":{"nodes":[]}},
		    {"number":102,"title":"A2","url":"https://gh/102","state":"OPEN","repository":{"nameWithOwner":"acme/app"},
		     "labels":{"nodes":[{"name":"needs-info"}]},"assignees":{"nodes":[]},
		     "blockedBy":{"nodes":[{"number":101,"state":"CLOSED","repository":{"nameWithOwner":"acme/app"}},
		                           {"number":7,"state":"OPEN","repository":{"nameWithOwner":"acme/other"}}]}},
		    {"number":5,"title":"elsewhere","url":"https://gh/o5","state":"OPEN","repository":{"nameWithOwner":"acme/other"},
		     "labels":{"nodes":[]},"assignees":{"nodes":[]},"blockedBy":{"nodes":[]}}
		  ]}}}}}`))
	}))
	defer srv.Close()
	var tr Tracker = Guard(newTestGH(t, srv.URL, ""), config.TrackerConfig{}, config.ExternalWrites{}, nil)
	rel, ok := AsRelations(tr)
	if !ok {
		t.Fatal("guarded GitHub tracker must expose Relations")
	}
	parent, kids, err := rel.Children(t.Context(), "100")
	if err != nil {
		t.Fatal(err)
	}
	if parent.Title != "Parent" || len(kids) != 2 {
		t.Fatalf("parent = %+v kids = %d", parent, len(kids))
	}
	if kids[0].Task.Key != "101" || !kids[0].Closed || kids[0].Task.Description != "do a1" {
		t.Fatalf("kid 0 = %+v", kids[0])
	}
	got, _ := json.Marshal(kids[1].BlockedBy)
	if string(got) != `[{"key":"101","closed":true},{"key":"acme/other#7","closed":false}]` || kids[1].Task.Labels[0] != "needs-info" {
		t.Fatalf("kid 1 = %+v blockers %s", kids[1], got)
	}
}

func TestJiraChildren(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/rest/api/3/issue/ACME-1"):
			if strings.HasSuffix(r.URL.Path, "/comment") {
				w.Write([]byte(`{"comments":[]}`))
				return
			}
			w.Write([]byte(`{"key":"ACME-1","fields":{"summary":"Epic"}}`))
		case r.URL.Path == "/rest/api/3/search/jql":
			body, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(body), `parent = \"ACME-1\"`) {
				t.Errorf("jql = %s", body)
			}
			w.Write([]byte(`{"issues":[
			  {"key":"ACME-2","fields":{"summary":"first","status":{"name":"Done","statusCategory":{"key":"done"}},"issuelinks":[]}},
			  {"key":"ACME-3","fields":{"summary":"second","status":{"name":"To Do","statusCategory":{"key":"new"}},"issuelinks":[
			    {"type":{"name":"Blocks","inward":"is blocked by"},"inwardIssue":{"key":"ACME-2","fields":{"status":{"statusCategory":{"key":"done"}}}}},
			    {"type":{"name":"Blocks","inward":"is blocked by"},"outwardIssue":{"key":"ACME-9"}},
			    {"type":{"name":"Relates","inward":"relates to"},"inwardIssue":{"key":"ACME-8","fields":{}}}
			  ]}}
			],"isLast":true}`))
		default:
			t.Errorf("unexpected %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	parent, kids, err := newTestJira(t, srv.URL, "").Children(t.Context(), "ACME-1")
	if err != nil {
		t.Fatal(err)
	}
	if parent.Title != "Epic" || len(kids) != 2 || kids[0].Task.Title != "first" || !kids[0].Closed || kids[1].Closed {
		t.Fatalf("parent = %+v kids = %+v", parent, kids)
	}
	if len(kids[1].BlockedBy) != 1 || kids[1].BlockedBy[0].Key != "ACME-2" || !kids[1].BlockedBy[0].Closed {
		t.Fatalf("blockers = %+v", kids[1].BlockedBy)
	}
}
