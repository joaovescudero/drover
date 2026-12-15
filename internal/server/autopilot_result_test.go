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
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

// apResultEnv: project "auto" with autopilot enabled, hosted by w1, plus a
// direct DB handle for counts and fault injection.
type apResultEnv struct {
	t    *testing.T
	s    *Server
	ts   *httptest.Server
	db   *sql.DB
	toks map[string]string
}

func newAPResultEnv(t *testing.T) *apResultEnv {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "auto")
	writeFile(t, filepath.Join(dir, "project.yaml"), `id: auto
tracker: {type: github_issues, owner: o, repo: r, api_url: "http://127.0.0.1:1", token: secret:T}
external_writes: {task_create: false}
intake: {enabled: false}
hosts: [w1, w2]
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
autopilot: {enabled: true}
`)
	writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	e := &apResultEnv{t: t, toks: map[string]string{
		"admin": strings.Repeat("a", 20), "w1": strings.Repeat("b", 20), "w2": strings.Repeat("c", 20)}}
	t.Setenv("T_AP_ADMIN", e.toks["admin"])
	t.Setenv("T_AP_W1", e.toks["w1"])
	t.Setenv("T_AP_W2", e.toks["w2"])
	dataDir := filepath.Join(root, "data")
	s, err := New(&Config{DataDir: dataDir, ProjectsDir: filepath.Join(root, "projects"), AdminToken: "osenv:T_AP_ADMIN",
		Workers: map[string]string{"w1": "osenv:T_AP_W1", "w2": "osenv:T_AP_W2"}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	e.s = s
	e.ts = httptest.NewServer(s.routes())
	t.Cleanup(e.ts.Close)
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dataDir, "drover.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e.db = db
	// a fresh quota reading so recheck does not block on quota_unknown
	now := time.Now()
	if err := s.store.SetUsage("auto", &model.Usage{Pct: 10, HasPct: true, Status: "allowed", ResetsAt: now.Add(time.Hour), At: now}); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *apResultEnv) claim(w string, lease time.Duration) *protocol.AutopilotCycle {
	e.t.Helper()
	c, err := e.s.store.ClaimCycle("auto", w, lease)
	if err != nil || c == nil {
		e.t.Fatalf("claim: %v %v", c, err)
	}
	return c
}

func (e *apResultEnv) post(w, id string, res protocol.AutopilotResult) (int, string) {
	e.t.Helper()
	b, _ := json.Marshal(res)
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/worker/autopilot/"+id+"/result", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+e.toks[w])
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Error(err)
		return 0, ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (e *apResultEnv) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *apResultEnv) ingests() int {
	return e.count(`SELECT COUNT(*) FROM ingests WHERE project='auto'`)
}

func (e *apResultEnv) findings() int {
	return e.count(`SELECT COUNT(*) FROM autopilot_findings WHERE project='auto'`)
}

func (e *apResultEnv) cycle(id string) *protocol.AutopilotCycle {
	e.t.Helper()
	c, err := e.s.store.GetCycle(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func twoFindings() protocol.AutopilotResult {
	return protocol.AutopilotResult{Summary: "ok", Findings: []protocol.AutopilotFinding{
		{Title: "Fix lint error", Briefing: "## Problem\nlint fails", Fingerprint: "lint"},
		{Title: "Add healthz tests", Briefing: "## Problem\nno test", Fingerprint: "healthz"},
	}}
}

// TestAutopilotResultLostLease: a result posted after the lease expired
// creates nothing and gets 409, whether or not a sweep already failed it.
func TestAutopilotResultLostLease(t *testing.T) {
	e := newAPResultEnv(t)

	// expired but not swept yet: stays as it is
	c := e.claim("w1", time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	if code, body := e.post("w1", c.ID, twoFindings()); code != 409 {
		t.Fatalf("expired lease: %d %s", code, body)
	}
	if n, f := e.ingests(), e.findings(); n != 0 || f != 0 {
		t.Fatalf("expired lease created %d ingests, %d findings", n, f)
	}
	if got := e.cycle(c.ID); got.Status != protocol.CycleRunning {
		t.Fatalf("expired, unswept cycle changed: %+v", got)
	}

	// a new claim for the project fails the stale cycle
	c2 := e.claim("w1", time.Hour)
	if got := e.cycle(c.ID); got.Status != protocol.CycleFailed {
		t.Fatalf("stale cycle not failed: %+v", got)
	}
	if code, body := e.post("w1", c.ID, twoFindings()); code != 409 {
		t.Fatalf("failed cycle: %d %s", code, body)
	}
	if n, f := e.ingests(), e.findings(); n != 0 || f != 0 {
		t.Fatalf("failed cycle created %d ingests, %d findings", n, f)
	}
	if got := e.cycle(c.ID); got.Status != protocol.CycleFailed || len(got.Findings) != 0 {
		t.Fatalf("failed cycle changed: %+v", got)
	}

	// another worker cannot finish c2, and the owner then can, exactly once
	if code, _ := e.post("w2", c2.ID, twoFindings()); code != 409 {
		t.Fatalf("other worker: %d", code)
	}
	if code, body := e.post("w1", c2.ID, twoFindings()); code != 204 {
		t.Fatalf("owner: %d %s", code, body)
	}
	if code, _ := e.post("w1", c2.ID, twoFindings()); code != 409 {
		t.Fatalf("second POST: %d", code)
	}
	if n, f := e.ingests(), e.findings(); n != 2 || f != 2 {
		t.Fatalf("got %d ingests, %d findings, want 2/2", n, f)
	}
}

// TestAutopilotResultConcurrent: two simultaneous POSTs of the same result
// create each finding's ingest exactly once.
func TestAutopilotResultConcurrent(t *testing.T) {
	e := newAPResultEnv(t)
	c := e.claim("w1", time.Hour)
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i], _ = e.post("w1", c.ID, twoFindings())
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("concurrent POSTs did not finish (deadlock?)")
	}
	if !(codes[0] == 204 && codes[1] == 409 || codes[0] == 409 && codes[1] == 204) {
		t.Fatalf("codes %v, want one 204 and one 409", codes)
	}
	if n, f := e.ingests(), e.findings(); n != 2 || f != 2 {
		t.Fatalf("got %d ingests, %d findings, want 2/2", n, f)
	}
	for _, fp := range []string{"lint", "healthz"} {
		if n := e.count(`SELECT COUNT(*) FROM autopilot_findings f JOIN ingests i ON i.id=f.ingest_id WHERE f.fingerprint=?`, fp); n != 1 {
			t.Fatalf("fingerprint %s: %d rows", fp, n)
		}
	}
	if got := e.cycle(c.ID); got.Status != protocol.CycleDone {
		t.Fatalf("cycle: %+v", got)
	}
}

// TestAutopilotResultRollback: a DB error on the second finding rolls back
// the whole result; a retry afterwards creates exactly one ingest per finding.
func TestAutopilotResultRollback(t *testing.T) {
	e := newAPResultEnv(t)
	c := e.claim("w1", time.Hour)
	if _, err := e.db.Exec(`CREATE TRIGGER fail_second_finding BEFORE INSERT ON autopilot_findings
		WHEN NEW.cycle_id='` + c.ID + `' AND (SELECT COUNT(*) FROM autopilot_findings WHERE cycle_id=NEW.cycle_id) >= 1
		BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	if code, body := e.post("w1", c.ID, twoFindings()); code != 500 || !strings.Contains(body, "injected failure") {
		t.Fatalf("faulty insert: %d %s", code, body)
	}
	if n, f := e.ingests(), e.findings(); n != 0 || f != 0 {
		t.Fatalf("rollback left %d ingests, %d findings", n, f)
	}
	got := e.cycle(c.ID)
	if got.Status != protocol.CycleRunning || got.LeaseUntil.Before(time.Now()) {
		t.Fatalf("cycle after rollback: %+v", got)
	}
	if _, err := e.db.Exec(`DROP TRIGGER fail_second_finding`); err != nil {
		t.Fatal(err)
	}
	if code, body := e.post("w1", c.ID, twoFindings()); code != 204 {
		t.Fatalf("retry: %d %s", code, body)
	}
	if n, f := e.ingests(), e.findings(); n != 2 || f != 2 {
		t.Fatalf("got %d ingests, %d findings, want 2/2", n, f)
	}
	got = e.cycle(c.ID)
	if got.Status != protocol.CycleDone || len(got.Findings) != 2 {
		t.Fatalf("cycle: %+v", got)
	}
	for _, f := range got.Findings {
		if f.Outcome != "created" || f.IngestID == "" {
			t.Fatalf("finding: %+v", f)
		}
	}
}

// TestAutopilotResultOutcomes keeps the per-finding outcomes: invalid,
// duplicate within a result and against earlier cycles, repo sanitising,
// over_limit, plus the summary and findings_json.
func TestAutopilotResultOutcomes(t *testing.T) {
	e := newAPResultEnv(t)
	c := e.claim("w1", time.Hour)
	res := protocol.AutopilotResult{Summary: "extra", Findings: []protocol.AutopilotFinding{
		{Title: "A", Briefing: "  ", Fingerprint: "empty"},
		{Title: "Fix lint", Briefing: "b1", Fingerprint: "lint", Repo: "nope"},
		{Title: "Fix lint again", Briefing: "b2", Fingerprint: "LINT"},
		{Title: "Two", Briefing: "b3", Fingerprint: "two", Repo: "app"},
		{Title: "Three", Briefing: "b4", Fingerprint: "three"},
		{Title: "Four", Briefing: "b5", Fingerprint: "four"},
	}}
	if code, body := e.post("w1", c.ID, res); code != 204 {
		t.Fatalf("%d %s", code, body)
	}
	got := e.cycle(c.ID)
	want := []string{"invalid", "created", "duplicate", "created", "created", "over_limit"}
	for i, f := range got.Findings {
		if f.Outcome != want[i] {
			t.Fatalf("finding %d: outcome %q, want %q", i, f.Outcome, want[i])
		}
		if (f.Outcome == "created") != (f.IngestID != "") {
			t.Fatalf("finding %d ingest id: %+v", i, f)
		}
	}
	in1, _ := e.s.store.GetIngest(got.Findings[1].IngestID)
	in3, _ := e.s.store.GetIngest(got.Findings[3].IngestID)
	if in1.Repo != "" || in3.Repo != "app" || in1.Source != "autopilot" {
		t.Fatalf("repo hints: %q %q source %q", in1.Repo, in3.Repo, in1.Source)
	}
	wantSum := "6 sugestão(ões): 3 tarefa(s) criada(s), 1 duplicada(s), 1 bloqueada(s) por limite\nextra"
	if got.Summary != wantSum {
		t.Fatalf("summary %q", got.Summary)
	}

	// a later cycle sees the earlier findings as duplicates
	c2 := e.claim("w1", time.Hour)
	if code, body := e.post("w1", c2.ID, protocol.AutopilotResult{Findings: []protocol.AutopilotFinding{
		{Title: "Fix lint", Briefing: "b", Fingerprint: "lint"}}}); code != 204 {
		t.Fatalf("%d %s", code, body)
	}
	if got := e.cycle(c2.ID); got.Findings[0].Outcome != "duplicate" {
		t.Fatalf("cross-cycle dedupe: %+v", got.Findings)
	}
	if n := e.ingests(); n != 3 {
		t.Fatalf("ingests %d", n)
	}
}

// TestCompleteCycleRollsBack: an fn error rolls back its writes and keeps
// the cycle claimable.
func TestCompleteCycleRollsBack(t *testing.T) {
	e := newAPResultEnv(t)
	c := e.claim("w1", time.Hour)
	errBoom := io.ErrUnexpectedEOF
	err := e.s.store.CompleteCycle(c.ID, "w1", 0, func(tx *store.CycleTx) (string, []protocol.AutopilotFinding, error) {
		if _, err := tx.CreateIngest("auto", "t", "b", nil, "autopilot", ""); err != nil {
			return "", nil, err
		}
		return "", nil, errBoom
	})
	if err != errBoom {
		t.Fatalf("err %v", err)
	}
	if n := e.ingests(); n != 0 {
		t.Fatalf("ingests %d", n)
	}
	if err := e.s.store.CompleteCycle(c.ID, "w2", 0, func(*store.CycleTx) (string, []protocol.AutopilotFinding, error) {
		t.Fatal("fn ran for another worker")
		return "", nil, nil
	}); err != store.ErrNotFound {
		t.Fatalf("other worker: %v", err)
	}
}
