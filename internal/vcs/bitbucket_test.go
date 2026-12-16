package vcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

const bbToken = "ATATTbitbuckettoken"

func newTestBitbucket(t *testing.T, h http.Handler) (*Bitbucket, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "me@example.com" || p != bbToken {
			http.Error(w, "bad auth", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	sec := secrets.NewStatic("p", map[string]string{"BB": bbToken})
	b, err := newBitbucket(config.RepoConfig{Owner: "ws", Repo: "app", Token: "secret:BB", Username: "me@example.com", APIURL: srv.URL, BaseBranch: "main"}, sec)
	if err != nil {
		t.Fatal(err)
	}
	return b, srv
}

func TestBitbucketCloneAndCreds(t *testing.T) {
	sec := secrets.NewStatic("p", map[string]string{"BB": bbToken})
	b, err := newBitbucket(config.RepoConfig{Owner: "ws", Repo: "app", Token: "secret:BB", Username: "me@example.com"}, sec)
	if err != nil {
		t.Fatal(err)
	}
	if b.CloneURL() != "https://bitbucket.org/ws/app.git" {
		t.Errorf("clone = %s", b.CloneURL())
	}
	if u, p := b.GitCredentials(); u != "x-bitbucket-api-token-auth" || p != bbToken {
		t.Errorf("creds user = %s", u)
	}
}

func TestBitbucketChecksPaginationAndStates(t *testing.T) {
	cases := []struct {
		name   string
		page1  []string
		page2  []string
		want   string
		checks int
	}{
		{"none", nil, nil, model.CheckNone, 0},
		{"success over two pages", []string{"SUCCESSFUL"}, []string{"SUCCESSFUL"}, model.CheckSuccess, 2},
		{"pending", []string{"SUCCESSFUL"}, []string{"INPROGRESS"}, model.CheckPending, 2},
		{"failure", []string{"INPROGRESS"}, []string{"FAILED"}, model.CheckFailure, 2},
		{"stopped", []string{"STOPPED"}, nil, model.CheckFailure, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var srvURL string
			b, srv := newTestBitbucket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repositories/ws/app/commit/abc/statuses" {
					http.NotFound(w, r)
					return
				}
				mk := func(states []string, prefix string) []map[string]string {
					out := []map[string]string{}
					for i, s := range states {
						out = append(out, map[string]string{"key": fmt.Sprintf("%s%d", prefix, i), "state": s, "description": "d"})
					}
					return out
				}
				if r.URL.Query().Get("page") == "2" {
					writeJSON(w, map[string]any{"values": mk(tc.page2, "b")})
					return
				}
				resp := map[string]any{"values": mk(tc.page1, "a")}
				if tc.page2 != nil {
					resp["next"] = srvURL + "/repositories/ws/app/commit/abc/statuses?pagelen=100&page=2"
				}
				writeJSON(w, resp)
			}))
			srvURL = srv.URL
			cs, err := b.Checks(context.Background(), &model.PullRequest{ID: "1", HeadSHA: "abc"})
			if err != nil {
				t.Fatal(err)
			}
			if cs.State != tc.want || len(cs.Checks) != tc.checks {
				t.Errorf("state=%s n=%d, want %s n=%d", cs.State, len(cs.Checks), tc.want, tc.checks)
			}
		})
	}
}

func TestBitbucketPRAndReviews(t *testing.T) {
	var created map[string]any
	b, _ := newTestBitbucket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repositories/ws/app/pullrequests":
			if r.URL.Query().Get("q") != `source.branch.name="feat/x"` || r.URL.Query().Get("state") != "OPEN" {
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			writeJSON(w, map[string]any{"values": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/repositories/ws/app/pullrequests":
			_ = json.NewDecoder(r.Body).Decode(&created)
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"id": 5, "state": "OPEN", "source": map[string]any{"branch": map[string]string{"name": "feat/x"}, "commit": map[string]string{"hash": "abc123"}}})
		case r.URL.Path == "/repositories/ws/app/pullrequests/5":
			writeJSON(w, map[string]any{"id": 5, "state": "MERGED", "links": map[string]any{"html": map[string]string{"href": "https://bitbucket.org/ws/app/pull-requests/5"}},
				"participants": []any{
					map[string]any{"user": map[string]string{"display_name": "Ann", "uuid": "{a}"}, "approved": true, "state": "approved", "participated_on": "2024-01-01T00:00:00Z"},
					map[string]any{"user": map[string]string{"display_name": "Bob", "nickname": "bob", "uuid": "{b}"}, "approved": false, "state": "changes_requested"},
					map[string]any{"user": map[string]string{"display_name": "Cid"}, "approved": false, "state": nil},
				}})
		default:
			http.NotFound(w, r)
		}
	}))
	ctx := context.Background()
	if pr, err := b.FindOpenPR(ctx, "feat/x"); err != nil || pr != nil {
		t.Fatalf("find = %v %v", pr, err)
	}
	pr, err := b.OpenPR(ctx, model.PROptions{Title: "t", Body: "b", Branch: "feat/x", Base: "main", Draft: true})
	if err != nil {
		t.Fatal(err)
	}
	if pr.ID != "5" || pr.HeadSHA != "abc123" || pr.State != "open" {
		t.Errorf("pr = %+v", pr)
	}
	if created["description"] != "b" || created["close_source_branch"] != true || created["draft"] != true ||
		created["destination"].(map[string]any)["branch"].(map[string]any)["name"] != "main" {
		t.Errorf("payload = %v", created)
	}
	got, err := b.GetPR(ctx, "5")
	if err != nil || got.State != "merged" || !got.Merged {
		t.Fatalf("get = %+v %v", got, err)
	}
	rv, err := b.Reviews(ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	if len(rv) != 2 || rv[0].State != "APPROVED" || rv[0].Author != "Ann" || rv[1].State != "CHANGES_REQUESTED" || rv[1].Author != "bob" {
		t.Errorf("reviews = %+v", rv)
	}
}

func TestBitbucketCommentsReplyMerge(t *testing.T) {
	var srvURL string
	var reply map[string]any
	var resolvedPath string
	var merge map[string]any
	b, srv := newTestBitbucket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repositories/ws/app/pullrequests/5/comments":
			if r.URL.Query().Get("page") == "2" {
				writeJSON(w, map[string]any{"values": []any{
					map[string]any{"id": 3, "content": map[string]string{"raw": "done"}, "user": map[string]string{"display_name": "Dev"}, "parent": map[string]int{"id": 1}, "created_on": "2024-01-01T00:00:03Z"},
					map[string]any{"id": 4, "content": map[string]string{"raw": "gone"}, "deleted": true, "created_on": "2024-01-01T00:00:04Z"},
					map[string]any{"id": 6, "content": map[string]string{"raw": "general"}, "user": map[string]string{"display_name": "Ann"}, "created_on": "2024-01-01T00:00:06Z"},
				}})
				return
			}
			writeJSON(w, map[string]any{
				"next": srvURL + "/repositories/ws/app/pullrequests/5/comments?pagelen=100&page=2",
				"values": []any{
					map[string]any{"id": 1, "content": map[string]string{"raw": "fix this"}, "user": map[string]string{"display_name": "Bot", "nickname": "reviewbot"},
						"inline": map[string]any{"path": "a.go", "to": 12}, "resolution": map[string]any{"type": "resolved"}, "created_on": "2024-01-01T00:00:01Z"},
					map[string]any{"id": 2, "content": map[string]string{"raw": "old line"}, "user": map[string]string{"display_name": "Bot"},
						"inline": map[string]any{"path": "b.go", "from": 7, "to": nil}, "resolution": nil, "created_on": "2024-01-01T00:00:02Z"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repositories/ws/app/pullrequests/5/comments":
			_ = json.NewDecoder(r.Body).Decode(&reply)
			w.WriteHeader(http.StatusCreated)
			writeJSON(w, map[string]any{"id": 9})
		case r.Method == http.MethodPost && r.URL.Path == "/repositories/ws/app/pullrequests/5/comments/2/resolve":
			resolvedPath = r.URL.Path
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodPost && r.URL.Path == "/repositories/ws/app/pullrequests/5/merge":
			_ = json.NewDecoder(r.Body).Decode(&merge)
			writeJSON(w, map[string]any{"id": 5, "state": "MERGED"})
		default:
			http.NotFound(w, r)
		}
	}))
	srvURL = srv.URL
	ctx := context.Background()
	pr := &model.PullRequest{ID: "5", Number: 5}
	cs, err := b.Comments(ctx, pr)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 4 {
		t.Fatalf("got %d: %+v", len(cs), cs)
	}
	c1, c2, c3, c6 := cs[0], cs[1], cs[2], cs[3]
	if c1.Kind != model.CommentInline || !c1.Resolved || c1.Line != 12 || c1.Path != "a.go" || c1.ThreadID != "1" || c1.Author != "reviewbot" {
		t.Errorf("c1 = %+v", c1)
	}
	if c2.Resolved || c2.Line != 7 || c2.ThreadID != "2" {
		t.Errorf("c2 = %+v", c2)
	}
	if c3.ID != "3" || c3.ThreadID != "1" || !c3.Resolved || c3.Kind != model.CommentInline || c3.Author != "Dev" {
		t.Errorf("reply = %+v", c3)
	}
	if c6.Kind != model.CommentIssue || c6.ThreadID != "6" || c6.Resolved {
		t.Errorf("general = %+v", c6)
	}

	if err := b.Reply(ctx, pr, c2, "fixed", true); !errors.Is(err, ErrNotResolved) {
		t.Fatalf("err = %v", err)
	}
	if reply["parent"].(map[string]any)["id"] != float64(2) || reply["content"].(map[string]any)["raw"] != "fixed" {
		t.Errorf("reply = %v", reply)
	}
	if resolvedPath == "" {
		t.Error("resolve not attempted")
	}

	for method, want := range map[string]string{"": "squash", "merge": "merge_commit", "rebase": "fast_forward"} {
		if err := b.Merge(ctx, pr, method); err != nil {
			t.Fatal(err)
		}
		if merge["merge_strategy"] != want || merge["close_source_branch"] != true {
			t.Errorf("%q: merge = %v", method, merge)
		}
	}
}

func TestBitbucketClosePRDeclines(t *testing.T) {
	var method, path string
	b, _ := newTestBitbucket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		writeJSON(w, map[string]any{"id": 5, "state": "DECLINED"})
	}))
	if err := b.ClosePR(context.Background(), &model.PullRequest{ID: "5", Number: 5}); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPost || path != "/repositories/ws/app/pullrequests/5/decline" {
		t.Errorf("%s %s", method, path)
	}
}
