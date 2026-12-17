package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestErrorsCarryNoQueryOrCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "  "+strings.Repeat("é", 400)+"  ", http.StatusBadRequest)
	}))
	defer srv.Close()
	c := New(srv.URL+"/", Options{Auth: func(r *http.Request) { r.SetBasicAuth("me", "s3cr3t") }})
	_, err := c.Do(context.Background(), http.MethodGet, "/search?token=s3cr3t", nil, nil)
	if !IsStatus(err, http.StatusBadRequest) {
		t.Fatalf("err = %v", err)
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "GET /search: HTTP 400: é") || strings.Contains(msg, "s3cr3t") || len(msg) > 600 || !strings.HasSuffix(msg, "é…") {
		t.Fatalf("err = %q", msg)
	}

	srv.Close()
	_, err = c.Do(context.Background(), http.MethodGet, "/search?token=s3cr3t", nil, nil)
	if err == nil || strings.Contains(err.Error(), "s3cr3t") || !strings.HasPrefix(err.Error(), "GET /search: ") {
		t.Fatalf("err = %v", err)
	}
}

func TestETagCache(t *testing.T) {
	var hits, notModified int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.Header.Get("If-None-Match") == `"v1"` {
			notModified++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		w.Write([]byte(`{"n":7}`))
	}))
	defer srv.Close()
	for _, cached := range []bool{false, true} {
		hits, notModified = 0, 0
		c := New(srv.URL, Options{ETagCache: cached})
		for i := 0; i < 2; i++ {
			var out struct{ N int }
			if _, err := c.Do(context.Background(), http.MethodGet, "/x", nil, &out); err != nil || out.N != 7 {
				t.Fatalf("cached=%v: out=%+v err=%v", cached, out, err)
			}
		}
		if want := map[bool]int{false: 0, true: 1}[cached]; notModified != want || hits != 2 {
			t.Errorf("cached=%v: hits=%d 304s=%d", cached, hits, notModified)
		}
	}
}

func TestUpload(t *testing.T) {
	var got, ct, extra string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, h, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		b := make([]byte, 16)
		n, _ := f.Read(b)
		got, ct, extra = h.Filename+":"+string(b[:n]), h.Header.Get("Content-Type"), r.Header.Get("X-Extra")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "a.png")
	os.WriteFile(file, []byte("PNG"), 0o600)
	if err := New(srv.URL, Options{}).Upload(context.Background(), "/up", "file", "shot.png", "", file, map[string]string{"X-Extra": "1"}, nil); err != nil {
		t.Fatal(err)
	}
	if got != "shot.png:PNG" || ct != "application/octet-stream" || extra != "1" {
		t.Errorf("got=%q ct=%q extra=%q", got, ct, extra)
	}
}

func TestGitHubHosts(t *testing.T) {
	for _, tc := range []struct{ api, gql, web string }{
		{"", "https://api.github.com/graphql", "github.com"},
		{"https://api.acme.ghe.com/", "https://api.acme.ghe.com/graphql", "acme.ghe.com"},
		{"https://ghe.corp.io/api/v3/", "https://ghe.corp.io/api/graphql", "ghe.corp.io"},
	} {
		g, err := NewGitHub(tc.api, "t")
		if err != nil {
			t.Fatal(err)
		}
		if g.graphqlURL != tc.gql || g.WebHost() != tc.web {
			t.Errorf("%q: gql=%s web=%s", tc.api, g.graphqlURL, g.WebHost())
		}
	}
	if _, err := NewGitHub("not a url", "t"); err == nil {
		t.Error("want error for an api_url without host")
	}
}

func TestGitHubGraphQLAndLogin(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-GitHub-Api-Version") == "" || r.Header.Get("User-Agent") != "drover" {
			t.Errorf("headers = %v", r.Header)
		}
		switch r.URL.Path {
		case "/api/graphql":
			w.Write([]byte(`{"errors":[{"type":"NOT_FOUND","message":"no repo"}]}`))
		case "/api/v3/user":
			w.Write([]byte(`{"login":"octo"}`))
		}
	}))
	defer srv.Close()
	g, err := NewGitHub(srv.URL+"/api/v3", "tok")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.GraphQL(context.Background(), "query{}", nil, nil); err == nil || !strings.Contains(err.Error(), "NOT_FOUND: no repo") {
		t.Errorf("err = %v", err)
	}
	for who, want := range map[string]string{"@me": "octo", "@ME": "octo", "@bob": "bob", "bob": "bob"} {
		if got, err := g.Login(context.Background(), who); err != nil || got != want {
			t.Errorf("%s: %q %v", who, got, err)
		}
	}
	if strings.Join(paths[:2], ",") != "/api/graphql,/api/v3/user" {
		t.Errorf("paths = %v", paths)
	}
}

func TestCredentialsStayOnTheAPIHost(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization") != ""
	}))
	defer other.Close()
	c := New("https://api.example.test", Options{Auth: func(r *http.Request) { r.SetBasicAuth("me", "s3cr3t") }})
	if _, err := c.Do(context.Background(), http.MethodGet, other.URL+"/page2", nil, nil); err == nil {
		t.Fatal("request to another host succeeded")
	}
	if leaked {
		t.Fatal("credentials sent to another host")
	}
}

func TestNextLinksOnTheAPIHostAreFollowedWhateverItsSpelling(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	base := strings.Replace(srv.URL, "http://127.0.0.1", "HTTP://127.0.0.1", 1)
	c := New(base, Options{})
	if _, err := c.Do(context.Background(), http.MethodGet, srv.URL+"/page2", nil, nil); err != nil {
		t.Fatal(err)
	}
}
