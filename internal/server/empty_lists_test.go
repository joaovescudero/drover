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

// TestEmptyListsAreArrays: on an empty control plane every list endpoint
// answers with a JSON array `[]`, never `null` — clients (the Apple app)
// decode them as arrays and fail on null. Checks the raw body, since decoding
// null into a Go slice does not error.
func TestEmptyListsAreArrays(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mkProjects bool
	}{{"empty projects_dir", true}, {"missing projects_dir", false}} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tok := strings.Repeat("a", 20)
			t.Setenv("T_ADMIN", tok)
			projects := filepath.Join(root, "projects")
			if tc.mkProjects {
				if err := os.MkdirAll(projects, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			cfg := &Config{DataDir: filepath.Join(root, "data"), ProjectsDir: projects, AdminToken: "osenv:T_ADMIN"}
			s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(s.routes())
			defer ts.Close()
			for _, path := range []string{"/api/projects", "/api/workers", "/api/runs", "/api/ingest", "/api/queues", "/api/autopilot"} {
				req, _ := http.NewRequest("GET", ts.URL+path, nil)
				req.Header.Set("Authorization", "Bearer "+tok)
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(res.Body)
				res.Body.Close()
				if res.StatusCode != 200 || strings.TrimSpace(string(b)) != "[]" {
					t.Errorf("GET %s = %d %q, want 200 []", path, res.StatusCode, b)
				}
			}
		})
	}
}
