package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/worker"
)

var pngBytes = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 64)...)

func rawReq(t *testing.T, method, url, tok string, body []byte) (*http.Response, []byte) {
	t.Helper()
	req, _ := http.NewRequest(method, url, bytes.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func TestAttachmentsAPI(t *testing.T) {
	root := t.TempDir()
	for _, p := range []struct{ id, host string }{{"acme", "w1"}, {"other", "w2"}} {
		writeFile(t, filepath.Join(root, "projects", p.id, "project.yaml"), `
id: `+p.id+`
hosts: [`+p.host+`]
tracker: {type: none}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
		writeFile(t, filepath.Join(root, "projects", p.id, "workflow.yaml"), "steps:\n  - {id: hello, type: log, with: {message: hi}}\n")
	}
	adminTok, w1Tok, w2Tok := strings.Repeat("a", 20), strings.Repeat("b", 20), strings.Repeat("c", 20)
	t.Setenv("TA_ADMIN", adminTok)
	t.Setenv("TA_W1", w1Tok)
	t.Setenv("TA_W2", w2Tok)
	s, err := New(&Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:TA_ADMIN", Workers: map[string]string{"w1": "osenv:TA_W1", "w2": "osenv:TA_W2"}},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	up := ts.URL + "/api/attachments?project=acme&name=imagem-1.png"
	resp, body := rawReq(t, "POST", up, adminTok, pngBytes)
	if resp.StatusCode != 200 {
		t.Fatalf("upload: %d %s", resp.StatusCode, body)
	}
	var a protocol.Attachment
	json.Unmarshal(body, &a)
	if !strings.HasPrefix(a.ID, "att_") || a.Name != "imagem-1.png" || a.Mime != "image/png" || a.Size != int64(len(pngBytes)) ||
		a.Ref != "![imagem-1.png](attachment:"+a.ID+")" || a.Project != "acme" {
		t.Fatalf("attachment = %+v", a)
	}
	for _, c := range []struct {
		name, url, tok string
		body           []byte
		code           int
	}{
		{"text", up, adminTok, []byte("hello world"), 415},
		{"svg", up, adminTok, []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"></svg>`), 415},
		{"too big", up, adminTok, append(append([]byte{}, pngBytes...), make([]byte, 10<<20)...), 413},
		{"bad project", ts.URL + "/api/attachments?project=nope&name=x.png", adminTok, pngBytes, 400},
		{"no auth", up, "", pngBytes, 401},
		{"worker token", up, w1Tok, pngBytes, 401},
	} {
		if resp, b := rawReq(t, "POST", c.url, c.tok, c.body); resp.StatusCode != c.code {
			t.Errorf("%s: got %d %s, want %d", c.name, resp.StatusCode, b, c.code)
		}
	}
	// weird names are sanitized and get the right extension
	resp, body = rawReq(t, "POST", ts.URL+"/api/attachments?project=acme&name=../../evil%20name", adminTok, pngBytes)
	var b2 protocol.Attachment
	json.Unmarshal(body, &b2)
	if resp.StatusCode != 200 || b2.Name != "evil-name.png" {
		t.Errorf("sanitized name = %q (%d)", b2.Name, resp.StatusCode)
	}

	resp, body = rawReq(t, "GET", ts.URL+"/api/attachments/"+a.ID, adminTok, nil)
	if resp.StatusCode != 200 || !bytes.Equal(body, pngBytes) || resp.Header.Get("Content-Type") != "image/png" ||
		resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "inline") {
		t.Fatalf("admin get: %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := rawReq(t, "GET", ts.URL+"/api/attachments/att_missing", adminTok, nil); resp.StatusCode != 404 {
		t.Errorf("missing: %d", resp.StatusCode)
	}
	if resp, _ := rawReq(t, "GET", ts.URL+"/api/attachments/"+a.ID, "", nil); resp.StatusCode != 401 {
		t.Errorf("admin get without token: %d", resp.StatusCode)
	}
	wurl := ts.URL + "/api/worker/attachments/" + a.ID
	if resp, _ := rawReq(t, "GET", wurl, w2Tok, nil); resp.StatusCode != 404 {
		t.Errorf("other project's worker: %d", resp.StatusCode)
	}
	if resp, b := rawReq(t, "GET", wurl, w1Tok, nil); resp.StatusCode != 200 || !bytes.Equal(b, pngBytes) {
		t.Errorf("own worker: %d", resp.StatusCode)
	}
	if resp, _ := rawReq(t, "GET", wurl, "", nil); resp.StatusCode != 401 {
		t.Errorf("worker get without token: %d", resp.StatusCode)
	}
}

// TestIngestWithImageToJira: an image pasted in the briefing is downloaded by
// the worker and uploaded as a Jira attachment of the new issue.
func TestIngestWithImageToJira(t *testing.T) {
	var mu sync.Mutex
	var uploads []string
	var desc string
	jira := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/rest/api/3/issue":
			b, _ := io.ReadAll(r.Body)
			desc = string(b)
			w.Write([]byte(`{"key":"ACME-1"}`))
		case r.Method == "POST" && r.URL.Path == "/rest/api/3/issue/ACME-1/attachments":
			f, fh, err := r.FormFile("file")
			if err == nil {
				data, _ := io.ReadAll(f)
				if bytes.Equal(data, pngBytes) && r.Header.Get("X-Atlassian-Token") == "no-check" {
					uploads = append(uploads, fh.Filename)
				}
			}
			w.Write([]byte(`[]`))
		case r.Method == "GET" && r.URL.Path == "/rest/api/3/issue/ACME-1":
			w.Write([]byte(`{"key":"ACME-1","fields":{"summary":"Bug"}}`))
		default:
			w.Write([]byte(`{"comments":[],"issues":[]}`))
		}
	}))
	defer jira.Close()
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "hood")
	writeFile(t, filepath.Join(proj, "project.yaml"), `
id: hood
tracker: {type: jira, base_url: `+jira.URL+`, email: e, token: secret:T, query: "project = ACME", create: {project_key: ACME}}
ingest: {enabled: true, review_spec: false}
intake: {enabled: false}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
	writeFile(t, filepath.Join(proj, "workflow.yaml"), "steps:\n  - {id: hello, type: log, with: {message: hi}}\n")
	adminTok, wTok := strings.Repeat("a", 20), strings.Repeat("w", 20)
	t.Setenv("TJ_ADMIN", adminTok)
	t.Setenv("TJ_WK", wTok)
	writeFile(t, filepath.Join(root, "wk", "secrets", "hood.env"), "T=tok\n")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := New(&Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
		AdminToken: "osenv:TJ_ADMIN", Workers: map[string]string{"wk": "osenv:TJ_WK"}}, log)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w, _ := worker.New(&worker.Config{Server: ts.URL, Token: "osenv:TJ_WK", Name: "wk", DataDir: filepath.Join(root, "wk")}, log)
	w.TitleAgent = titleAgent("")
	go w.Run(ctx)

	resp, body := rawReq(t, "POST", ts.URL+"/api/attachments?project=hood&name=imagem-1.png", adminTok, pngBytes)
	if resp.StatusCode != 200 {
		t.Fatalf("upload: %s", body)
	}
	var a protocol.Attachment
	json.Unmarshal(body, &a)
	admin := client.New(ts.URL, adminTok)
	if _, err := admin.Do(ctx, "POST", "/api/ingest", protocol.CreateIngestRequest{Project: "hood",
		Briefing: "Bug no login\n\n" + a.Ref + "\n\nfim"}, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	var in protocol.Ingest
	for time.Now().Before(deadline) {
		var list []protocol.Ingest
		admin.Do(ctx, "GET", "/api/ingest", nil, &list)
		if len(list) == 1 && list[0].Status != "pending" && list[0].Status != "processing" {
			in = list[0]
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if in.Status != "done" || in.TaskKey != "ACME-1" {
		t.Fatalf("ingest = %+v", in)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(uploads, ",") != "imagem-1.png" {
		t.Fatalf("uploads = %v", uploads)
	}
	if !strings.Contains(desc, "attachment:"+a.ID) {
		t.Fatalf("description lost the ref: %s", desc)
	}
	if left, _ := filepath.Glob(filepath.Join(root, "wk", "projects", "hood", "tmp", "ingest-*")); len(left) != 0 {
		t.Errorf("ingest temp dir not removed: %v", left)
	}
}
