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
	runs, err := e.s.store.ListRuns(project, "", "", 100)
	if err != nil {
		e.t.Fatal(err)
	}
	return runs
}

func (e *ingestAuthEnv) autopilotIngest(project, fingerprint string) string {
	e.t.Helper()
	c, err := e.s.store.ClaimCycle(project, "autopilot-test", time.Hour)
	if err != nil || c == nil {
		e.t.Fatalf("claim cycle: %v %v", c, err)
	}
	var id string
	if err := e.s.store.CompleteCycle(c.ID, "autopilot-test", 0, func(tx *store.CycleTx) (string, []protocol.AutopilotFinding, error) {
		var err error
		if id, err = tx.CreateIngest(project, "finding", "b", nil, ""); err != nil {
			return "", nil, err
		}
		return "", nil, tx.AddFinding(project, fingerprint, "finding", "finding", id)
	}); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func taskResult(key string) protocol.IngestResult {
	return protocol.IngestResult{Task: &model.Task{Key: key, Title: "t " + key, URL: "https://tracker/" + key, Internal: true}}
}

const notClaimed = `"ingest not claimed by this worker"`

func TestIngestResultNonOwner(t *testing.T) {
	e := newIngestAuthEnv(t)

	_, rep, err := e.s.store.RecordError(store.ErrorOccurrence{Fingerprint: "fp1", Kind: "run", Project: "acme",
		Target: "acme", Title: "Error: boom", Briefing: "b"}, time.Hour, 10)
	if err != nil || rep == nil || rep.IngestID == "" {
		t.Fatalf("record error: %+v %v", rep, err)
	}
	ap := e.autopilotIngest("acme", "fpa")
	inbox, err := e.s.store.CreateIngest(store.NewIngest{Project: "acme", Title: "briefing", Briefing: "b"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{rep.IngestID, ap, inbox.ID} {
		e.expectClaimed("w1", id)
	}

	for _, id := range []string{rep.IngestID, ap, inbox.ID} {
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
	if code, body := e.post("w2", "does-not-exist", taskResult("X-1")); code != 404 {
		t.Fatalf("unknown ingest: %d %s", code, body)
	}

	if code, body := e.post("w2", inbox.ID, protocol.IngestResult{Error: "nope"}); code != 409 || !strings.Contains(body, notClaimed) {
		t.Fatalf("w2 error result: %d %s", code, body)
	}
	if code, body := e.post("w3", inbox.ID, protocol.IngestResult{Error: "nope"}); code != 409 || !strings.Contains(body, notClaimed) {
		t.Fatalf("w3 error result: %d %s", code, body)
	}
	if in := e.ingest(inbox.ID); in.Status != "processing" || in.WorkerID != "w1" || in.Error != "" {
		t.Fatalf("ingest marked failed by non-owner: %+v", in)
	}

	for _, id := range []string{rep.IngestID, ap, inbox.ID} {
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
	if n := len(e.runs("acme")); n != 3 {
		t.Fatalf("runs = %d, want 3", n)
	}
}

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
	if code, _ := e.post("w1", id, protocol.IngestResult{Error: "late"}); code != 409 {
		t.Fatalf("late error: %d", code)
	}
	if in := e.ingest(id); in.Status != "done" || in.Error != "" {
		t.Fatalf("ingest = %+v", in)
	}
}

func TestIngestResultReclaimed(t *testing.T) {
	e := newIngestAuthEnv(t)
	in, err := e.s.store.CreateIngest(store.NewIngest{Project: "acme", Title: "briefing", Briefing: "b"})
	if err != nil {
		t.Fatal(err)
	}
	e.expectClaimed("w1", in.ID)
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
	in, err := e.s.store.CreateIngest(store.NewIngest{Project: "acme", Title: "t", Briefing: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := retry(in.ID); code != 409 || body != `{"error":"ingest not retryable"}` {
		t.Fatalf("pending = %d %s", code, body)
	}
	e.expectClaimed("w1", in.ID)
	if code, body := e.post("w1", in.ID, protocol.IngestResult{Error: "x"}); code != 204 {
		t.Fatalf("error result: %d %s", code, body)
	}
	if code, body := retry(in.ID); code != 204 {
		t.Fatalf("failed = %d %s", code, body)
	}
	if got := e.ingest(in.ID); got.Status != "pending" || got.WorkerID != "" || got.Error != "" {
		t.Fatalf("after retry = %+v", got)
	}
	e.expectClaimed("w1", in.ID)
	if code, body := e.post("w1", in.ID, taskResult("DONE-1")); code != 204 {
		t.Fatalf("task result: %d %s", code, body)
	}
	if code, body := retry(in.ID); code != 409 || body != `{"error":"ingest not retryable"}` {
		t.Fatalf("done = %d %s", code, body)
	}
}

func (e *ingestAuthEnv) renew(w, id string) int {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/worker/ingest/"+id+"/renew", nil)
	req.Header.Set("Authorization", "Bearer "+e.toks[w])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func usageCall(id string) []protocol.UsageRecord {
	return []protocol.UsageRecord{{ID: id, Step: "ingest_title", Provider: "claude-code", Model: "haiku", Measured: true, At: time.Now()}}
}

func TestIngestResultIdempotentResend(t *testing.T) {
	e := newIngestAuthEnv(t)
	var reports []errorReport
	e.s.opts.onReport = func(r errorReport) { reports = append(reports, r) }

	_, rep, err := e.s.store.RecordError(store.ErrorOccurrence{Fingerprint: "fp3", Kind: "run", Project: "acme",
		Target: "acme", Title: "Error: resend", Briefing: "b"}, time.Hour, 10)
	if err != nil || rep == nil {
		t.Fatalf("record error: %+v %v", rep, err)
	}
	id := rep.IngestID
	e.expectClaimed("w1", id)
	res := taskResult("SAME-1")
	res.Calls = usageCall("u1")
	if code, body := e.post("w1", id, res); code != 204 {
		t.Fatalf("first: %d %s", code, body)
	}
	first := e.ingest(id)
	res.Calls = usageCall("u2")
	for i := 0; i < 2; i++ {
		if code, body := e.post("w1", id, res); code != 204 {
			t.Fatalf("resend %d: %d %s", i, code, body)
		}
	}
	if runs := e.runs("acme"); len(runs) != 1 || runs[0].ID != first.RunID {
		t.Fatalf("runs = %+v", runs)
	}
	if n := e.count(`SELECT COUNT(*) FROM usage WHERE project='acme'`); n != 1 {
		t.Fatalf("usage rows = %d, want 1", n)
	}
	if got := e.ingest(id); got.Status != "done" || got.TaskKey != "SAME-1" || got.RunID != first.RunID || !got.UpdatedAt.Equal(first.UpdatedAt) {
		t.Fatalf("ingest = %+v (first %+v)", got, first)
	}
	if r, _ := e.s.store.ErrorReportByIngest(id); r == nil || r.TaskKey != "SAME-1" {
		t.Fatalf("error report = %+v", r)
	}

	for _, tc := range []struct {
		w   string
		res protocol.IngestResult
	}{
		{"w3", taskResult("SAME-1")},
		{"w2", taskResult("SAME-1")},
		{"w1", taskResult("OTHER-1")},
		{"w1", protocol.IngestResult{Error: "late"}},
	} {
		if code, body := e.post(tc.w, id, tc.res); code != 409 || !strings.Contains(body, notClaimed) {
			t.Fatalf("%s %+v: %d %s", tc.w, tc.res, code, body)
		}
	}

	failed, err := e.s.store.CreateIngest(store.NewIngest{Project: "acme", Title: "briefing", Briefing: "b"})
	if err != nil {
		t.Fatal(err)
	}
	e.expectClaimed("w1", failed.ID)
	if code, body := e.post("w1", failed.ID, protocol.IngestResult{Error: "tracker down"}); code != 204 {
		t.Fatalf("failed: %d %s", code, body)
	}
	if code, body := e.post("w1", failed.ID, protocol.IngestResult{Error: "tracker down"}); code != 204 {
		t.Fatalf("failed resend: %d %s", code, body)
	}
	if code, body := e.post("w1", failed.ID, taskResult("LATE-1")); code != 409 || !strings.Contains(body, notClaimed) {
		t.Fatalf("task after failure: %d %s", code, body)
	}
	if code, body := e.post("w3", failed.ID, protocol.IngestResult{Error: "tracker down"}); code != 409 || !strings.Contains(body, notClaimed) {
		t.Fatalf("other worker failure resend: %d %s", code, body)
	}
	n := 0
	for _, r := range reports {
		if r.IngestID == failed.ID {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("reports for failed ingest = %d, want 1: %+v", n, reports)
	}
}

func TestIngestResultPendingOrReclaimed(t *testing.T) {
	e := newIngestAuthEnv(t)
	in, err := e.s.store.CreateIngest(store.NewIngest{Project: "acme", Title: "briefing", Briefing: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := e.post("w1", in.ID, taskResult("P-1")); code != 409 || !strings.Contains(body, notClaimed) {
		t.Fatalf("pending: %d %s", code, body)
	}
	e.expectClaimed("w1", in.ID)
	if _, err := e.db.Exec(`UPDATE ingests SET updated_at=? WHERE id=?`, time.Now().Add(-6*time.Minute).UnixMilli(), in.ID); err != nil {
		t.Fatal(err)
	}
	e.expectClaimed("w3", in.ID)
	if code, body := e.post("w1", in.ID, taskResult("P-1")); code != 409 || !strings.Contains(body, notClaimed) {
		t.Fatalf("reclaimed: %d %s", code, body)
	}
}

func TestRenewIngestClaim(t *testing.T) {
	e := newIngestAuthEnv(t)
	in, err := e.s.store.CreateIngest(store.NewIngest{Project: "acme", Title: "briefing", Briefing: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if code := e.renew("w1", in.ID); code != 409 {
		t.Fatalf("pending renew = %d", code)
	}
	e.expectClaimed("w1", in.ID)
	old := time.Now().Add(-4 * time.Minute)
	if _, err := e.db.Exec(`UPDATE ingests SET updated_at=? WHERE id=?`, old.UnixMilli(), in.ID); err != nil {
		t.Fatal(err)
	}
	if code := e.renew("w1", in.ID); code != 204 {
		t.Fatalf("owner renew = %d", code)
	}
	if got := e.ingest(in.ID); !got.UpdatedAt.After(old.Add(time.Minute)) {
		t.Fatalf("updated_at not renewed: %v", got.UpdatedAt)
	}
	for _, w := range []string{"w2", "w3"} {
		if code := e.renew(w, in.ID); code != 409 {
			t.Fatalf("%s renew = %d", w, code)
		}
	}
	if code := e.renew("w1", "nope"); code != 404 {
		t.Fatalf("unknown renew = %d", code)
	}
	if code, _ := e.post("w1", in.ID, taskResult("R-1")); code != 204 {
		t.Fatalf("result = %d", code)
	}
	if code := e.renew("w1", in.ID); code != 409 {
		t.Fatalf("done renew = %d", code)
	}
}

func TestWorkerIngestProcessError(t *testing.T) {
	e := newIngestAuthEnv(t)
	var reports []errorReport
	e.s.opts.onReport = func(r errorReport) { reports = append(reports, r) }
	b, _ := json.Marshal([]protocol.ProcessError{
		{Kind: protocol.ProcessErrorIngest, Project: "acme", Op: "orphan_task", IngestID: "in-9", Message: "ingest in-9: orphan T-1", Count: 1},
		{Kind: protocol.ProcessErrorProcess, Project: "acme", Op: "heartbeat", Message: "down", Count: 5},
	})
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/worker/errors", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+e.toks["w1"])
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 204 || len(reports) != 2 {
		t.Fatalf("status=%d reports=%+v", resp.StatusCode, reports)
	}
	if r := reports[0]; r.Kind != reportIngest || r.Op != "orphan_task" || r.IngestID != "in-9" || r.Worker != "w1" {
		t.Fatalf("orphan report = %+v", r)
	}
	if r := reports[1]; r.Kind != reportProcess || r.IngestID != "" {
		t.Fatalf("process report = %+v", r)
	}
}
