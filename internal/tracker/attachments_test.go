package tracker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/secrets"
)

func localImages(t *testing.T) (string, []model.LocalAttachment) {
	t.Helper()
	dir := t.TempDir()
	var out []model.LocalAttachment
	for i, id := range []string{"att_one", "att_two"} {
		p := filepath.Join(dir, id+".png")
		if err := os.WriteFile(p, []byte("\x89PNG-"+id), 0o600); err != nil {
			t.Fatal(err)
		}
		out = append(out, model.LocalAttachment{ID: id, Name: []string{"imagem-1.png", "imagem-2.png"}[i], Path: p, Mime: "image/png"})
	}
	return dir, out
}

const imgBody = "Veja ![imagem-1.png](attachment:att_one) e ![imagem-2.png](attachment:att_two)."

func TestJiraCreateUploadsAttachments(t *testing.T) {
	var mu sync.Mutex
	var uploads []string
	failSecond := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/rest/api/3/issue":
			var body struct{ Fields map[string]any }
			json.NewDecoder(r.Body).Decode(&body)
			b, _ := json.Marshal(body.Fields["description"])
			if !strings.Contains(string(b), "![imagem-1.png](attachment:att_one)") {
				t.Errorf("description lost the ref: %s", b)
			}
			w.Write([]byte(`{"key":"ACME-9"}`))
		case r.Method == "POST" && r.URL.Path == "/rest/api/3/issue/ACME-9/attachments":
			if r.Header.Get("X-Atlassian-Token") != "no-check" || !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
				t.Errorf("bad headers: %v", r.Header)
			}
			f, fh, err := r.FormFile("file")
			if err != nil {
				t.Errorf("no file part: %v", err)
				return
			}
			data, _ := io.ReadAll(f)
			uploads = append(uploads, fh.Filename+"="+string(data))
			if failSecond && len(uploads) == 2 {
				w.WriteHeader(500)
				w.Write([]byte(`{"errorMessages":["boom"]}`))
				return
			}
			w.Write([]byte(`[{"id":"1"}]`))
		case r.Method == "GET" && r.URL.Path == "/rest/api/3/issue/ACME-9":
			w.Write([]byte(`{"key":"ACME-9","fields":{"summary":"T"}}`))
		default:
			w.Write([]byte(`{"comments":[]}`))
		}
	}))
	defer srv.Close()
	j, err := NewJira(config.TrackerConfig{Type: "jira", BaseURL: srv.URL, Email: "e", Token: "t",
		Create: config.CreateConfig{ProjectKey: "ACME"}}, secrets.NewStatic("p", nil))
	if err != nil {
		t.Fatal(err)
	}
	_, atts := localImages(t)
	var warns []string
	task, err := j.Create(context.Background(), model.TaskDraft{Title: "T", Description: imgBody,
		Attachments: append(atts, atts[0]), Warn: func(m string) { warns = append(warns, m) }})
	if err != nil || task.Key != "ACME-9" {
		t.Fatalf("create = %+v %v", task, err)
	}
	if strings.Join(uploads, ",") != "imagem-1.png=\x89PNG-att_one,imagem-2.png=\x89PNG-att_two" {
		t.Fatalf("uploads = %q", uploads)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "imagem-2.png") {
		t.Fatalf("warns = %v", warns)
	}
}

// fakeGH puts a `gh` script first on PATH. It records args, the body file
// and the token, then prints an issue URL (or fails without one).
func fakeGH(t *testing.T, fail bool) string {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	os.MkdirAll(out, 0o700)
	script := `#!/bin/sh
if [ "$3" = "--help" ]; then echo "      --attach file   Attach an image"; exit 0; fi
for a in "$@"; do echo "$a"; done > '` + out + `/args'
prev=""
for a in "$@"; do if [ "$prev" = "--body-file" ]; then cat "$a" > '` + out + `/body'; fi; prev="$a"; done
echo "$GH_TOKEN" > '` + out + `/token'
echo "$HOME" > '` + out + `/home'
`
	if fail {
		script += "echo 'HTTP 403: token ghp_secret lacks push' >&2\nexit 1\n"
	} else {
		script += "echo 'https://github.com/acme/app/issues/77'\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return out
}

func ghServer(t *testing.T, created *map[string]any) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/repos/acme/app/issues":
			json.NewDecoder(r.Body).Decode(created)
			w.Write([]byte(`{"number":5,"title":"T","html_url":"https://github.com/acme/app/issues/5","state":"open"}`))
		case r.Method == "GET" && r.URL.Path == "/repos/acme/app/issues/77":
			w.Write([]byte(`{"number":77,"title":"T","body":"b","html_url":"https://github.com/acme/app/issues/77","state":"open"}`))
		case r.URL.Path == "/user":
			w.Write([]byte(`{"login":"me"}`))
		default:
			w.Write([]byte(`[]`))
		}
	}))
}

func newGH(t *testing.T, url string) *GitHubIssues {
	g, err := NewGitHubIssues(config.TrackerConfig{Type: "github_issues", APIURL: url, Owner: "acme", Repo: "app", Token: "secret:GH",
		Create: config.CreateConfig{Labels: []string{"ai-agent"}, Assignee: "@me"}}, secrets.NewStatic("p", map[string]string{"GH": "ghp_secret"}))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGitHubCreateWithGHAttach(t *testing.T) {
	out := fakeGH(t, false)
	var created map[string]any
	srv := ghServer(t, &created)
	defer srv.Close()
	g := newGH(t, srv.URL)
	_, atts := localImages(t)
	work := t.TempDir()
	task, err := g.Create(context.Background(), model.TaskDraft{Title: "T", Description: imgBody, Labels: []string{"x"},
		Attachments: append(atts, atts[1]), WorkDir: work})
	if err != nil || task.Key != "77" || task.URL != "https://github.com/acme/app/issues/77" {
		t.Fatalf("task = %+v err=%v", task, err)
	}
	if created != nil {
		t.Fatalf("REST create should not be called: %v", created)
	}
	body, _ := os.ReadFile(filepath.Join(out, "body"))
	want := "Veja ![imagem-1.png](" + atts[0].Path + ")<!-- drover:attachment:att_one --> e ![imagem-2.png](" +
		atts[1].Path + ")<!-- drover:attachment:att_two -->."
	if string(body) != want {
		t.Fatalf("body file:\n%s\nwant:\n%s", body, want)
	}
	args, _ := os.ReadFile(filepath.Join(out, "args"))
	a := string(args)
	for _, w := range []string{"issue\ncreate\n--repo\n", "acme/app\n--title\nT\n--body-file\n",
		"--attach\n" + atts[0].Path + "\n--attach\n" + atts[1].Path + "\n--label\nai-agent\n--label\nx\n--assignee\n@me\n"} {
		if !strings.Contains(a, w) {
			t.Errorf("args missing %q:\n%s", w, a)
		}
	}
	if strings.Count(a, "--attach") != 2 {
		t.Errorf("attachment not deduped:\n%s", a)
	}
	if tok, _ := os.ReadFile(filepath.Join(out, "token")); strings.TrimSpace(string(tok)) != "ghp_secret" {
		t.Errorf("GH_TOKEN = %q", tok)
	}
	if strings.Contains(a, "ghp_secret") {
		t.Error("token leaked into argv")
	}
	if home, _ := os.ReadFile(filepath.Join(out, "home")); !strings.HasPrefix(strings.TrimSpace(string(home)), work) {
		t.Errorf("HOME not isolated: %s", home)
	}
	if left, _ := filepath.Glob(filepath.Join(work, "gh-*")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

func TestGitHubCreateFallsBackWhenGHFails(t *testing.T) {
	fakeGH(t, true)
	var created map[string]any
	srv := ghServer(t, &created)
	defer srv.Close()
	g := newGH(t, srv.URL)
	_, atts := localImages(t)
	var warns []string
	task, err := g.Create(context.Background(), model.TaskDraft{Title: "T", Description: imgBody, Attachments: atts,
		Warn: func(m string) { warns = append(warns, m) }})
	if err != nil || task.Key != "5" {
		t.Fatalf("task = %+v err=%v", task, err)
	}
	if created["body"] != imgBody {
		t.Fatalf("REST body = %v", created["body"])
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "gh issue create failed") || strings.Contains(warns[0], "ghp_secret") {
		t.Fatalf("warns = %v", warns)
	}
}

func TestGitHubCreateWithoutGH(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no gh
	var created map[string]any
	srv := ghServer(t, &created)
	defer srv.Close()
	g := newGH(t, srv.URL)
	_, atts := localImages(t)
	var warns []string
	task, err := g.Create(context.Background(), model.TaskDraft{Title: "T", Description: imgBody, Attachments: atts,
		Warn: func(m string) { warns = append(warns, m) }})
	if err != nil || task.Key != "5" || created["body"] != imgBody {
		t.Fatalf("task = %+v err=%v created=%v", task, err, created)
	}
	if len(warns) != 1 || warns[0] != "gh indisponível; imagens não anexadas na issue" {
		t.Fatalf("warns = %v", warns)
	}
}

func TestGuardBlocksCreateWithAttachments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	t.Setenv("PATH", t.TempDir())
	g := newGH(t, srv.URL)
	_, atts := localImages(t)
	tr := Guard(g, config.TrackerConfig{Type: "github_issues"}, config.ExternalWrites{Mode: "internal"}, nil)
	if _, err := tr.Create(context.Background(), model.TaskDraft{Title: "T", Description: imgBody, Attachments: atts}); err == nil {
		t.Fatal("expected create to be blocked")
	}
}
