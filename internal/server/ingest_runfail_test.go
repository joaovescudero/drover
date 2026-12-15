package server

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

// failRuns makes every run insert fail with a non-UNIQUE error.
func (e *ingestAuthEnv) failRuns(on bool) {
	e.t.Helper()
	q := `DROP TRIGGER fail_runs`
	if on {
		q = `CREATE TRIGGER fail_runs BEFORE INSERT ON runs BEGIN SELECT RAISE(ABORT,'boom'); END;`
	}
	if _, err := e.db.Exec(q); err != nil {
		e.t.Fatal(err)
	}
}

// enableReports sends error reports (synchronously) to acme's inbox.
func (e *ingestAuthEnv) enableReports() {
	e.t.Helper()
	b, ok := e.s.bundle("acme")
	if !ok {
		e.t.Fatal("acme not loaded")
	}
	b.Project.Ingest.Enabled = true
	e.s.reports = &ErrorReportsConfig{Enabled: true, Project: "acme", MaxPerDay: 10}
	e.s.syncReports = true
}

// retry POSTs /api/ingest/{id}/retry as admin.
func (e *ingestAuthEnv) retry(id string) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.ts.URL+"/api/ingest/"+id+"/retry", nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["admin"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// listed returns the ingest as GET /api/ingest shows it.
func (e *ingestAuthEnv) listed(project, id string) map[string]any {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.ts.URL+"/api/ingest?project="+project, nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["admin"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var list []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		e.t.Fatal(err)
	}
	for _, in := range list {
		if in["id"] == id {
			return in
		}
	}
	e.t.Fatalf("ingest %s not listed", id)
	return nil
}

func (e *ingestAuthEnv) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *ingestAuthEnv) reportIngests() int {
	return e.count(`SELECT COUNT(*) FROM ingests WHERE source='error_report'`)
}

// expectRunFailed checks the API view of a run_failed ingest.
func (e *ingestAuthEnv) expectRunFailed(id, key string) {
	e.t.Helper()
	in := e.listed("acme", id)
	if in["status"] != "run_failed" || in["task_key"] != key || in["task_url"] != "https://tracker/"+key ||
		in["run_id"] != "" || in["error"] == "" {
		e.t.Fatalf("listed ingest = %+v", in)
	}
	if _, ok := in["task_json"]; ok {
		e.t.Fatalf("task_json exposed: %+v", in)
	}
}

// runFailed creates an ingest of the given source, has w1 finish it while
// run creation fails and returns its id.
func runFailed(t *testing.T, e *ingestAuthEnv, source, key string) string {
	t.Helper()
	e.enableReports()
	in, err := e.s.store.CreateIngest("acme", "briefing", "b", nil, source)
	if err != nil {
		t.Fatal(err)
	}
	if source == protocol.SourceAutopilot {
		if err := e.s.store.AddFinding("acme", "fp-"+key, "finding", "finding", "cyc", in.ID); err != nil {
			t.Fatal(err)
		}
	}
	e.expectClaimed("w1", in.ID)
	e.failRuns(true)
	if code, body := e.post("w1", in.ID, taskResult(key)); code != 204 {
		t.Fatalf("result: %d %s", code, body)
	}
	e.expectRunFailed(in.ID, key)
	if runs := e.runs("acme"); len(runs) != 0 {
		t.Fatalf("runs = %+v", runs)
	}
	return in.ID
}

func TestIngestRunFailedVisibleAndRetryable(t *testing.T) {
	e := newIngestAuthEnv(t)
	id := runFailed(t, e, "", "INT-1")
	if n := e.reportIngests(); n != 1 {
		t.Fatalf("error report ingests = %d, want 1", n)
	}

	// Retry while CreateRun still fails: non-2xx, still run_failed.
	if code, body := e.retry(id); code < 300 {
		t.Fatalf("retry with failing runs: %d %s", code, body)
	}
	e.expectRunFailed(id, "INT-1")

	e.failRuns(false)
	pending := e.count(`SELECT COUNT(*) FROM ingests WHERE status IN ('pending','processing')`)
	if code, body := e.retry(id); code != 204 {
		t.Fatalf("retry: %d %s", code, body)
	}
	runs := e.runs("acme")
	if len(runs) != 1 || runs[0].TaskKey != "INT-1" || runs[0].TaskTitle != "t INT-1" || runs[0].TaskURL != "https://tracker/INT-1" || runs[0].Repo != "app" {
		t.Fatalf("runs = %+v", runs)
	}
	tj, err := e.s.store.TaskJSON(runs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	var task map[string]any
	json.Unmarshal(tj, &task)
	if task["origin"] != "ingest" && task["Origin"] != "ingest" {
		t.Fatalf("task json = %s", tj)
	}
	if in := e.ingest(id); in.Status != "done" || in.Error != "" || in.RunID != runs[0].ID || in.TaskKey != "INT-1" {
		t.Fatalf("ingest = %+v", in)
	}
	if n := e.count(`SELECT COUNT(*) FROM ingests WHERE status IN ('pending','processing')`); n != pending {
		t.Fatalf("ingests requeued: %d, before %d", n, pending)
	}
	// Done now: not retryable.
	if code, body := e.retry(id); code != 409 {
		t.Fatalf("retry done: %d %s", code, body)
	}
	if n := len(e.runs("acme")); n != 1 {
		t.Fatalf("runs = %d", n)
	}
}

func TestIngestRunFailedAutopilot(t *testing.T) {
	e := newIngestAuthEnv(t)
	id := runFailed(t, e, protocol.SourceAutopilot, "AP-1")
	if k, run := e.finding(id); run != "" {
		t.Fatalf("finding after failure: %q %q", k, run)
	}
	if n := e.reportIngests(); n != 1 {
		t.Fatalf("error report ingests = %d, want 1", n)
	}
	e.failRuns(false)
	if code, body := e.retry(id); code != 204 {
		t.Fatalf("retry: %d %s", code, body)
	}
	runs := e.runs("acme")
	if len(runs) != 1 || runs[0].Source != "autopilot" || runs[0].TaskKey != "AP-1" {
		t.Fatalf("runs = %+v", runs)
	}
	if n := e.count(`SELECT COUNT(*) FROM events WHERE run_id=? AND message LIKE '%autopilot%'`, runs[0].ID); n == 0 {
		t.Fatal("no admin event")
	}
	if k, run := e.finding(id); k != "AP-1" || run != runs[0].ID {
		t.Fatalf("finding = %q %q", k, run)
	}
	if in := e.ingest(id); in.Status != "done" || in.RunID != runs[0].ID {
		t.Fatalf("ingest = %+v", in)
	}
}

// An error report whose run fails is not reported again (anti-loop), but is
// still run_failed and retryable.
func TestIngestRunFailedErrorReport(t *testing.T) {
	e := newIngestAuthEnv(t)
	_, rep, err := e.s.store.RecordError(store.ErrorOccurrence{Fingerprint: "fprf", Kind: "run", Project: "acme",
		Target: "acme", Title: "Error: rf", Briefing: "b"}, time.Hour, 10)
	if err != nil || rep == nil {
		t.Fatalf("record error: %+v %v", rep, err)
	}
	e.enableReports()
	e.expectClaimed("w1", rep.IngestID)
	e.failRuns(true)
	if code, body := e.post("w1", rep.IngestID, taskResult("REP-1")); code != 204 {
		t.Fatalf("result: %d %s", code, body)
	}
	e.expectRunFailed(rep.IngestID, "REP-1")
	if n := e.reportIngests(); n != 1 {
		t.Fatalf("error report ingests = %d, want 1", n)
	}
	e.failRuns(false)
	if code, body := e.retry(rep.IngestID); code != 204 {
		t.Fatalf("retry: %d %s", code, body)
	}
	if runs := e.runs("acme"); len(runs) != 1 || runs[0].Status != protocol.StatusQueued {
		t.Fatalf("runs = %+v", runs)
	}
}

func TestIngestRunFailedConcurrentRetry(t *testing.T) {
	e := newIngestAuthEnv(t)
	id := runFailed(t, e, "", "CC-1")
	e.failRuns(false)
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = e.retry(id)
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == 204 {
			ok++
		} else if c != 409 {
			t.Fatalf("codes = %v", codes)
		}
	}
	if ok != 1 || len(e.runs("acme")) != 1 {
		t.Fatalf("codes = %v, runs = %d", codes, len(e.runs("acme")))
	}
}

// An active run for the task already exists: the retry links it.
func TestIngestRunFailedRetryLinksActiveRun(t *testing.T) {
	e := newIngestAuthEnv(t)
	id := runFailed(t, e, protocol.SourceAutopilot, "ACT-1")
	e.failRuns(false)
	run, err := e.s.store.CreateRun("acme", "ACT-1", "t", "u", "app", protocol.StatusPending, []byte(`{}`))
	if err != nil || run == nil {
		t.Fatalf("create run: %+v %v", run, err)
	}
	if code, body := e.retry(id); code != 204 {
		t.Fatalf("retry: %d %s", code, body)
	}
	if in := e.ingest(id); in.Status != "done" || in.RunID != run.ID {
		t.Fatalf("ingest = %+v", in)
	}
	if k, r := e.finding(id); k != "ACT-1" || r != run.ID {
		t.Fatalf("finding = %q %q", k, r)
	}
	if n := len(e.runs("acme")); n != 1 {
		t.Fatalf("runs = %d", n)
	}
}

func TestIngestRetryStatuses(t *testing.T) {
	e := newIngestAuthEnv(t)
	pending, err := e.s.store.CreateIngest("acme", "p", "b", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := e.retry(pending.ID); code != 409 {
		t.Fatalf("retry pending: %d %s", code, body)
	}
	if code, _ := e.retry("nope"); code != 404 {
		t.Fatalf("retry unknown: %d", code)
	}
	e.expectClaimed("w1", pending.ID)
	if code, body := e.post("w1", pending.ID, protocol.IngestResult{Error: "x"}); code != 204 {
		t.Fatalf("error result: %d %s", code, body)
	}
	if code, body := e.retry(pending.ID); code != 204 {
		t.Fatalf("retry failed: %d %s", code, body)
	}
	if in := e.ingest(pending.ID); in.Status != "pending" || in.Error != "" {
		t.Fatalf("ingest = %+v", in)
	}
}
