package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func getBody(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestWebDir: with web_dir the server serves the dashboard's static files at
// /; without it / is a short notice, other paths 404, and the API still works.
func TestWebDir(t *testing.T) {
	t.Setenv("TW_ADMIN", strings.Repeat("a", 20))
	for _, withWeb := range []bool{false, true} {
		root := t.TempDir()
		cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: filepath.Join(root, "projects"),
			AdminToken: "osenv:TW_ADMIN"}
		if withWeb {
			cfg.WebDir = filepath.Join(root, "web")
			if err := os.MkdirAll(cfg.WebDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfg.WebDir, "index.html"), []byte("<title>dash</title>"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(s.routes())

		code, body := getBody(t, ts.URL+"/")
		switch {
		case withWeb && (code != 200 || !strings.Contains(body, "<title>dash</title>")):
			t.Errorf("web_dir set: GET / = %d %q", code, body)
		case !withWeb && (code != 200 || !strings.Contains(body, "web_dir")):
			t.Errorf("no web_dir: GET / = %d %q", code, body)
		}
		if code, _ := getBody(t, ts.URL+"/missing.js"); code != 404 {
			t.Errorf("withWeb=%v: GET /missing.js = %d, want 404", withWeb, code)
		}
		if code, body := getBody(t, ts.URL+"/healthz"); code != 200 || body != "ok" {
			t.Errorf("withWeb=%v: GET /healthz = %d %q", withWeb, code, body)
		}
		ts.Close()
	}
}

// LoadConfig resolves web_dir relative to server.yaml, like the other paths.
func TestLoadConfigWebDir(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(p, []byte("web_dir: ../drover-ui/web\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "..", "drover-ui", "web"); c.WebDir != filepath.Clean(want) {
		t.Errorf("WebDir = %q, want %q", c.WebDir, want)
	}
}
