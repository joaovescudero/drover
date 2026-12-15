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
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

// ingestAuthEnv: projects acme (hosts w1, w3) and beta (host w2), plus a
// direct handle on the DB for checks the store API does not expose.
type ingestAuthEnv struct {
	t    *testing.T
	s    *Server
	ts   *httptest.Server
	db   *sql.DB
	toks map[string]string
}

func newIngestAuthEnv(t *testing.T) *ingestAuthEnv {
	t.Helper()
	root := t.TempDir()
	for _, p := range []struct{ id, hosts string }{{"acme", "w1, w3"}, {"beta", "w2"}} {
		dir := filepath.Join(root, "projects", p.id)
		writeFile(t, filepath.Join(dir, "project.yaml"), "id: "+p.id+"\ntracker: {type: none}\nhosts: ["+p.hosts+"]\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n")
		writeFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: refine, type: log, with: {message: hi}}\n")
	}
	e := &ingestAuthEnv{t: t, toks: map[string]string{
		"admin": strings.Repeat("a", 20), "w1": strings.Repeat("b", 20), "w2": strings.Repeat("c", 20), "w3": strings.Repeat("d", 20)}}
	t.Setenv("T_ADMIN", e.toks["admin"])
	t.Setenv("T_W1", e.toks["w1"])
	t.Setenv("T_W2", e.toks["w2"])
	t.Setenv("T_W3", e.toks["w3"])
	dataDir := filepath.Join(root, "data")
	cfg := &Config{DataDir: dataDir, ProjectsDir: filepath.Join(root, "projects"), AdminToken: "osenv:T_ADMIN",
		Workers: map[string]string{"w1": "osenv:T_W1", "w2": "osenv:T_W2", "w3": "osenv:T_W3"}}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	return e
}

// post sends an ingest result as worker w and returns the status and body.
func (e *ingestAuthEnv) post(w, id string, res protocol.IngestResult) (int, string) {
	e.t.Helper()
	b, _ := json.Marshal(res)
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/worker/ingest/"+id+"/result", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+e.toks[w])
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (e *ingestAuthEnv) expectClaimed(w, id string) {
	e.t.Helper()
	list, err := e.s.store.ClaimIngests(w, e.s.projectsFor(w, nil))
	if err != nil {
		e.t.Fatal(err)
	}
	for _, in := range list {
		if in.ID == id {
			return
		}
	}
	e.t.Fatalf("%s did not claim ingest %s: %+v", w, id, list)
}

func (e *ingestAuthEnv) ingest(id string) *protocol.Ingest {
	e.t.Helper()
	in, err := e.s.store.GetIngest(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return in
}

func (e *ingestAuthEnv) runs(project string) []*protocol.Run {
	e.t.Helper()
	runs, err := e.s.store.ListRuns(project, "", 100)
	if err != nil {
		e.t.Fatal(err)
	}
	return runs
}

func (e *ingestAuthEnv) finding(ingestID string) (taskKey, runID string) {
	e.t.Helper()
	if err := e.db.QueryRow(`SELECT task_key, run_id FROM autopilot_findings WHERE ingest_id=?`, ingestID).Scan(&taskKey, &runID); err != nil {
		e.t.Fatal(err)
	}
	return
}

// taskResult is a successful result. Internal makes inbox ingests start a
// run too (the projects have no tracker, so no ingest.start_run).
func taskResult(key string) protocol.IngestResult {
	return protocol.IngestResult{Task: &model.Task{Key: key, Title: "t " + key, URL: "https://tracker/" + key, Internal: true}}
}

const notClaimed = `"ingest not claimed by this worker"`

// TestIngestResultNonOwner: a worker that neither holds the ingest nor serves
// its project gets 409 and causes no side effect, for every ingest source.
func TestIngestResultNonOwner(t *testing.T) {
	e := newIngestAuthEnv(t)

	// error_report
	_, rep, err := e.s.store.RecordError(store.ErrorOccurrence{Fingerprint: "fp1", Kind: "run", Project: "acme",
		Target: "acme", Title: "Error: boom", Briefing: "b"}, time.Hour, 10)
	if err != nil || rep == nil || rep.IngestID == "" {
		t.Fatalf("record error: %+v %v", rep, err)
	}
	// autopilot
	ap, err := e.s.store.CreateIngest("acme", "finding", "b", nil, protocol.SourceAutopilot)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.AddFinding("acme", "fpa", "finding", "finding", "cyc", ap.ID); err != nil {
		t.Fatal(err)
	}
	// inbox
	inbox, err := e.s.store.CreateIngest("acme", "briefing", "b", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{rep.IngestID, ap.ID, inbox.ID} {
		e.expectClaimed("w1", id)
	}

	for _, id := range []string{rep.IngestID, ap.ID, inbox.ID} {
		if code, body := e.post("w2", id, taskResult("EVIL-1")); code != 409 || !strings.Contains(body, notClaimed) {
			t.Fatalf("w2 result on %s: %d %s", id, code, body)
		}
		if in := e.ingest(id); in.Status != "processing" || in.WorkerID != "w1" || in.TaskKey != "" || in.RunID != "" {
			t.Fatalf("ingest changed: %+v", in)
		}
	}
	if runs := e.runs(""); len(runs) != 0 {
		t.Fatalf("runs created by non-owner: %+v", runs)
	}
	if r, _ := e.s.store.ErrorReportByIngest(rep.IngestID); r == nil || r.TaskKey != "" || r.TaskURL != "" {
		t.Fatalf("error report changed: %+v", r)
	}
	if k, run := e.finding(ap.ID); k != "" || run != "" {
		t.Fatalf("finding changed: %q %q", k, run)
	}
	if code, body := e.post("w2", "does-not-exist", taskResult("X-1")); code != 404 {
		t.Fatalf("unknown ingest: %d %s", code, body)
	}

	// Non-owner error result: 409, ingest not failed.
	if code, body := e.post("w2", inbox.ID, protocol.IngestResult{Error: "nope"}); code != 409 || !strings.Contains(body, notClaimed) {
		t.Fatalf("w2 error result: %d %s", code, body)
	}
	// Same for a worker that serves the project but does not hold the ingest.
	if code, body := e.post("w3", inbox.ID, protocol.IngestResult{Error: "nope"}); code != 409 || !strings.Contains(body, notClaimed) {
		t.Fatalf("w3 error result: %d %s", code, body)
	}
	if in := e.ingest(inbox.ID); in.Status != "processing" || in.WorkerID != "w1" || in.Error != "" {
		t.Fatalf("ingest marked failed by non-owner: %+v", in)
	}

	// The owner still finishes them normally.
	for _, id := range []string{rep.IngestID, ap.ID, inbox.ID} {
		if code, body := e.post("w1", id, taskResult("OK-"+id)); code != 204 {
			t.Fatalf("owner result on %s: %d %s", id, code, body)
		}
		in := e.ingest(id)
		if in.Status != "done" || in.TaskKey != "OK-"+id || in.RunID == "" {
			t.Fatalf("owner ingest: %+v", in)
		}
	}
	if r, _ := e.s.store.ErrorReportByIngest(rep.IngestID); r == nil || r.TaskKey != "OK-"+rep.IngestID {
		t.Fatalf("error report not linked: %+v", r)
	}
	if k, run := e.finding(ap.ID); k != "OK-"+ap.ID || run != e.ingest(ap.ID).RunID {
		t.Fatalf("finding not linked: %q %q", k, run)
	}
	if n := len(e.runs("acme")); n != 3 {
		t.Fatalf("runs = %d, want 3", n)
	}
}

// TestIngestResultTwice: a repeated result from the owner is rejected and
// creates no second run.
func TestIngestResultTwice(t *testing.T) {
	e := newIngestAuthEnv(t)
	_, rep, err := e.s.store.RecordError(store.ErrorOccurrence{Fingerprint: "fp2", Kind: "run", Project: "acme",
		Target: "acme", Title: "Error: twice", Briefing: "b"}, time.Hour, 10)
	if err != nil || rep == nil {
		t.Fatalf("record error: %+v %v", rep, err)
	}
	id := rep.IngestID
	e.expectClaimed("w1", id)

	if code, body := e.post("w1", id, taskResult("FIRST-1")); code != 204 {
		t.Fatalf("first: %d %s", code, body)
	}
	first := e.ingest(id)
	if code, body := e.post("w1", id, taskResult("SECOND-1")); code != 409 || !strings.Contains(body, notClaimed) {
		t.Fatalf("second: %d %s", code, body)
	}
	runs := e.runs("acme")
	if len(runs) != 1 || runs[0].TaskKey != "FIRST-1" {
		t.Fatalf("runs = %+v", runs)
	}
	in := e.ingest(id)
	if in.Status != "done" || in.TaskKey != "FIRST-1" || in.RunID != runs[0].ID || in.RunID != first.RunID {
		t.Fatalf("ingest = %+v", in)
	}
	if r, _ := e.s.store.ErrorReportByIngest(id); r == nil || r.TaskKey != "FIRST-1" {
		t.Fatalf("error report = %+v", r)
	}
	// An error result after success does not mark it failed either.
	if code, _ := e.post("w1", id, protocol.IngestResult{Error: "late"}); code != 409 {
		t.Fatalf("late error: %d", code)
	}
	if in := e.ingest(id); in.Status != "done" || in.Error != "" {
		t.Fatalf("ingest = %+v", in)
	}
}

// TestIngestResultReclaimed: a stale worker whose ingest was re-claimed by
// another worker cannot finish it; the new holder can.
func TestIngestResultReclaimed(t *testing.T) {
	e := newIngestAuthEnv(t)
	in, err := e.s.store.CreateIngest("acme", "briefing", "b", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	e.expectClaimed("w1", in.ID)
	// Stuck in processing for more than 5 minutes: w3 takes it over.
	if _, err := e.db.Exec(`UPDATE ingests SET updated_at=? WHERE id=?`, time.Now().Add(-6*time.Minute).UnixMilli(), in.ID); err != nil {
		t.Fatal(err)
	}
	e.expectClaimed("w3", in.ID)

	if code, body := e.post("w1", in.ID, taskResult("STALE-1")); code != 409 || !strings.Contains(body, notClaimed) {
		t.Fatalf("stale result: %d %s", code, body)
	}
	if runs := e.runs("acme"); len(runs) != 0 {
		t.Fatalf("stale worker created runs: %+v", runs)
	}
	if code, body := e.post("w3", in.ID, taskResult("NEW-1")); code != 204 {
		t.Fatalf("new holder: %d %s", code, body)
	}
	runs := e.runs("acme")
	if len(runs) != 1 || runs[0].TaskKey != "NEW-1" {
		t.Fatalf("runs = %+v", runs)
	}
	if got := e.ingest(in.ID); got.Status != "done" || got.WorkerID != "w3" || got.TaskKey != "NEW-1" || got.RunID != runs[0].ID {
		t.Fatalf("ingest = %+v", got)
	}
}

// TestRetryIngestStatus: the admin retry endpoint answers 404 for unknown
// ids, 409 for ingests that are not failed and 204 only when it requeued.
func TestRetryIngestStatus(t *testing.T) {
	e := newIngestAuthEnv(t)
	retry := func(id string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", e.ts.URL+"/api/ingest/"+id+"/retry", nil)
		req.Header.Set("Authorization", "Bearer "+e.toks["admin"])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(b))
	}
	if code, body := retry("nope"); code != 404 || body != `{"error":"ingest not found"}` {
		t.Fatalf("unknown = %d %s", code, body)
	}
	in, err := e.s.store.CreateIngest("acme", "t", "b", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := retry(in.ID); code != 409 || body != `{"error":"ingest not retryable"}` {
		t.Fatalf("pending = %d %s", code, body)
	}
	if _, err := e.db.Exec(`UPDATE ingests SET status='done' WHERE id=?`, in.ID); err != nil {
		t.Fatal(err)
	}
	if code, body := retry(in.ID); code != 409 || body != `{"error":"ingest not retryable"}` {
		t.Fatalf("done = %d %s", code, body)
	}
	if _, err := e.db.Exec(`UPDATE ingests SET status='failed', worker_id='w1', error='x' WHERE id=?`, in.ID); err != nil {
		t.Fatal(err)
	}
	if code, body := retry(in.ID); code != 204 {
		t.Fatalf("failed = %d %s", code, body)
	}
	if got := e.ingest(in.ID); got.Status != "pending" || got.WorkerID != "" || got.Error != "" {
		t.Fatalf("after retry = %+v", got)
	}
}
