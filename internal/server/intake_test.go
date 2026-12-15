package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

// intakeEnv: project "intk" with intake enabled, hosted by w1, plus a direct
// DB handle for counts and fault injection.
type intakeEnv struct {
	t   *testing.T
	ts  *httptest.Server
	db  *sql.DB
	tok string
}

func newIntakeEnv(t *testing.T) *intakeEnv {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "intk")
	writeFile(t, filepath.Join(dir, "project.yaml"), `id: intk
tracker: {type: github_issues, owner: o, repo: r, api_url: "http://127.0.0.1:1", token: secret:T}
intake: {enabled: true}
hosts: [w1]
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
`)
	writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	e := &intakeEnv{t: t, tok: strings.Repeat("b", 20)}
	t.Setenv("T_IN_ADMIN", strings.Repeat("a", 20))
	t.Setenv("T_IN_W1", e.tok)
	dataDir := filepath.Join(root, "data")
	s, err := New(&Config{DataDir: dataDir, ProjectsDir: filepath.Join(root, "projects"), AdminToken: "osenv:T_IN_ADMIN",
		Workers: map[string]string{"w1": "osenv:T_IN_W1"}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	e.ts = httptest.NewServer(s.routes())
	t.Cleanup(e.ts.Close)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "drover.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e.db = db
	return e
}

func (e *intakeEnv) post(keys ...string) (int, string) {
	e.t.Helper()
	req := protocol.IntakeRequest{Project: "intk"}
	for _, k := range keys {
		req.Tasks = append(req.Tasks, model.Task{Key: k, Title: "task " + k})
	}
	b, _ := json.Marshal(req)
	hr, _ := http.NewRequest("POST", e.ts.URL+"/api/worker/intake", bytes.NewReader(b))
	hr.Header.Set("Authorization", "Bearer "+e.tok)
	hr.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(hr)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (e *intakeEnv) created(keys ...string) int {
	e.t.Helper()
	code, body := e.post(keys...)
	if code != 200 {
		e.t.Fatalf("intake: %d %s", code, body)
	}
	var out struct{ Created int }
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		e.t.Fatal(err)
	}
	return out.Created
}

// counts returns the seen_tasks and runs rows for a key.
func (e *intakeEnv) counts(key string) (seen, runs int) {
	e.t.Helper()
	if err := e.db.QueryRow(`SELECT (SELECT COUNT(*) FROM seen_tasks WHERE project='intk' AND task_key=?),
		(SELECT COUNT(*) FROM runs WHERE project='intk' AND task_key=?)`, key, key).Scan(&seen, &runs); err != nil {
		e.t.Fatal(err)
	}
	return
}

// TestIntakeRetriesFailedRunCreation: a failed run insert returns 500 and
// leaves the task unseen, so the next poll creates its run exactly once.
func TestIntakeRetriesFailedRunCreation(t *testing.T) {
	e := newIntakeEnv(t)
	if _, err := e.db.Exec(`CREATE TRIGGER fail_runs BEFORE INSERT ON runs BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	if code, body := e.post("T-1"); code != 500 || !strings.Contains(body, "injected failure") {
		t.Fatalf("faulty insert: %d %s", code, body)
	}
	if seen, runs := e.counts("T-1"); seen != 0 || runs != 0 {
		t.Fatalf("failure left seen=%d runs=%d", seen, runs)
	}
	if _, err := e.db.Exec(`DROP TRIGGER fail_runs`); err != nil {
		t.Fatal(err)
	}
	if n := e.created("T-1"); n != 1 {
		t.Fatalf("retry created %d, want 1", n)
	}
	if n := e.created("T-1"); n != 0 {
		t.Fatalf("repeat created %d, want 0", n)
	}
	if seen, runs := e.counts("T-1"); seen != 1 || runs != 1 {
		t.Fatalf("got seen=%d runs=%d, want 1/1", seen, runs)
	}
}

// TestIntakeBatchPartialFailure: when task N fails, earlier tasks keep their
// runs and later tasks stay unseen; the next poll picks the rest up.
func TestIntakeBatchPartialFailure(t *testing.T) {
	e := newIntakeEnv(t)
	if _, err := e.db.Exec(`CREATE TRIGGER fail_b BEFORE INSERT ON runs WHEN NEW.task_key='B'
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	if code, body := e.post("A", "B", "C"); code != 500 {
		t.Fatalf("faulty batch: %d %s", code, body)
	}
	want := map[string][2]int{"A": {1, 1}, "B": {0, 0}, "C": {0, 0}}
	for k, w := range want {
		if seen, runs := e.counts(k); seen != w[0] || runs != w[1] {
			t.Fatalf("%s: seen=%d runs=%d, want %v", k, seen, runs, w)
		}
	}
	if _, err := e.db.Exec(`DROP TRIGGER fail_b`); err != nil {
		t.Fatal(err)
	}
	if n := e.created("A", "B", "C"); n != 2 {
		t.Fatalf("retry created %d, want 2", n)
	}
	if n := e.created("A", "B", "C"); n != 0 {
		t.Fatalf("repeat created %d, want 0", n)
	}
	for _, k := range []string{"A", "B", "C"} {
		if seen, runs := e.counts(k); seen != 1 || runs != 1 {
			t.Fatalf("%s: seen=%d runs=%d, want 1/1", k, seen, runs)
		}
	}
}
