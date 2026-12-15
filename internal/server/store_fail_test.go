package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

// Worker result endpoints answer 409 only when the row is not claimed/leased
// by the caller; a store failure is a 500 so the worker retries.

// postAs POSTs body to path with worker w's token.
func (e *apResultEnv) postAs(w, path string, body any) (int, string) {
	e.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", e.ts.URL+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+e.toks[w])
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// failUpdates makes every UPDATE on table fail until the returned func runs.
func (e *apResultEnv) failUpdates(table string) (restore func()) {
	e.t.Helper()
	if _, err := e.db.Exec(`CREATE TRIGGER fail_upd BEFORE UPDATE ON ` + table + ` BEGIN SELECT RAISE(ABORT,'injected'); END;`); err != nil {
		e.t.Fatal(err)
	}
	return func() {
		if _, err := e.db.Exec(`DROP TRIGGER fail_upd`); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *apResultEnv) expect(what string, wantCode int, code int, body string) {
	e.t.Helper()
	if code != wantCode {
		e.t.Fatalf("%s: got %d %s, want %d", what, code, body, wantCode)
	}
}

func TestRunUpdateStoreFailure(t *testing.T) {
	e := newAPResultEnv(t)
	run, err := e.s.store.CreateRun("auto", "AUTO-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := e.s.store.Lease("w1", "", []string{"auto"}, time.Minute, 0, nil); err != nil || got == nil || got.ID != run.ID {
		t.Fatalf("lease = %+v %v", got, err)
	}
	path := "/api/worker/runs/" + run.ID + "/update"
	up := protocol.RunUpdate{Status: protocol.StatusSucceeded, Message: "done"}

	restore := e.failUpdates("runs")
	code, body := e.postAs("w1", path, up)
	e.expect("injected failure", 500, code, body)
	restore()
	if got, _ := e.s.store.GetRun(run.ID); got.Status != protocol.StatusRunning {
		t.Fatalf("run changed by failed update: %+v", got)
	}
	code, body = e.postAs("w2", path, up)
	e.expect("other worker", 409, code, body)
	code, body = e.postAs("w1", path, up)
	e.expect("retry", 204, code, body)
	if got, _ := e.s.store.GetRun(run.ID); got.Status != protocol.StatusSucceeded {
		t.Fatalf("run = %+v", got)
	}
	// already terminal: a repeated (lost-response) update is a conflict
	code, body = e.postAs("w1", path, up)
	e.expect("repeat", 409, code, body)

	// a closed store is a 500 too, not a lost lease
	e.s.store.Close()
	code, body = e.postAs("w1", path, up)
	e.expect("closed store", 500, code, body)
}

func TestCloseResultStoreFailure(t *testing.T) {
	e := newAPResultEnv(t)
	run, err := e.s.store.CreateRun("auto", "AUTO-1", "t", "", "app", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`UPDATE runs SET status='failed', worker_id='w1', pr_url='https://github.com/o/r/pull/1' WHERE id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.s.store.CloseRun(run.ID, "", true, true); err != nil {
		t.Fatal(err)
	}
	if jobs, err := e.s.store.ClaimCloses("w1", []string{"auto"}); err != nil || len(jobs) != 1 {
		t.Fatalf("claim = %v %v", jobs, err)
	}
	path := "/api/worker/closes/" + run.ID + "/result"
	res := protocol.CloseResult{OK: true}

	restore := e.failUpdates("runs")
	code, body := e.postAs("w1", path, res)
	e.expect("injected failure", 500, code, body)
	restore()
	code, body = e.postAs("w2", path, res)
	e.expect("other worker", 409, code, body)
	code, body = e.postAs("w1", path, res)
	e.expect("retry", 204, code, body)
	if got, _ := e.s.store.GetRun(run.ID); got.CloseStatus != protocol.CloseDone {
		t.Fatalf("close status = %q", got.CloseStatus)
	}
	code, body = e.postAs("w1", path, res)
	e.expect("repeat", 409, code, body)
}

func TestIngestResultStoreFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  protocol.IngestResult
		want string
	}{
		{"error", protocol.IngestResult{Error: "boom"}, "failed"},
		{"task", protocol.IngestResult{Task: &model.Task{Key: "AUTO-7", URL: "https://x/7", Title: "t"}}, "done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newAPResultEnv(t)
			in, err := e.s.store.CreateIngest("auto", "t", "b", nil, "")
			if err != nil {
				t.Fatal(err)
			}
			if got, err := e.s.store.ClaimIngests("w1", []string{"auto"}); err != nil || len(got) != 1 {
				t.Fatalf("claim = %v %v", got, err)
			}
			path := "/api/worker/ingest/" + in.ID + "/result"

			restore := e.failUpdates("ingests")
			code, body := e.postAs("w1", path, tc.res)
			e.expect("injected failure", 500, code, body)
			restore()
			if got, _ := e.s.store.GetIngest(in.ID); got.Status != "processing" {
				t.Fatalf("ingest changed by failed finish: %+v", got)
			}
			if n := e.count(`SELECT COUNT(*) FROM runs WHERE project='auto'`); n != 0 {
				t.Fatalf("runs after failed finish = %d", n)
			}
			code, body = e.postAs("w2", path, tc.res)
			e.expect("other worker", 409, code, body)
			code, body = e.postAs("w1", path, tc.res)
			e.expect("retry", 204, code, body)
			got, _ := e.s.store.GetIngest(in.ID)
			if got.Status != tc.want || (tc.res.Task != nil && got.TaskKey != tc.res.Task.Key) {
				t.Fatalf("ingest = %+v", got)
			}
			code, body = e.postAs("w1", path, tc.res)
			e.expect("repeat", 409, code, body)
		})
	}
}

func TestAutopilotFailedResultStoreFailure(t *testing.T) {
	e := newAPResultEnv(t)
	c := e.claim("w1", time.Minute)
	res := protocol.AutopilotResult{Error: "boom"}

	restore := e.failUpdates("autopilot_cycles")
	code, body := e.post("w1", c.ID, res)
	e.expect("injected failure", 500, code, body)
	restore()
	if got := e.cycle(c.ID); got.Status != protocol.CycleRunning {
		t.Fatalf("cycle changed by failed finish: %+v", got)
	}
	code, body = e.post("w2", c.ID, res)
	e.expect("other worker", 409, code, body)
	code, body = e.post("w1", c.ID, res)
	e.expect("retry", 204, code, body)
	if got := e.cycle(c.ID); got.Status != protocol.CycleFailed {
		t.Fatalf("cycle = %+v", got)
	}
	code, body = e.post("w1", c.ID, res)
	e.expect("repeat", 409, code, body)

	code, body = e.post("w1", "nope", res)
	e.expect("unknown cycle", 404, code, body)
	// GetCycle failing (closed store) is a 500, not a 404
	e.s.store.Close()
	code, body = e.post("w1", c.ID, res)
	e.expect("closed store", 500, code, body)
}

// repoSetEvents counts the "repo set to" admin events of a run.
func (e *apResultEnv) repoSetEvents(runID string) int {
	e.t.Helper()
	evs, err := e.s.store.Events(runID, 0, 1000)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if strings.HasPrefix(ev.Message, "repo set to ") {
			n++
		}
	}
	return n
}

// TestSetRepoByStatus: only pending/queued runs can be re-routed; the event
// is written only when the repo actually changed.
func TestSetRepoByStatus(t *testing.T) {
	e := newAPResultEnv(t)
	for _, st := range []string{protocol.StatusPending, protocol.StatusQueued, protocol.StatusRunning,
		protocol.StatusSucceeded, protocol.StatusFailed, protocol.StatusCancelled} {
		run, err := e.s.store.CreateRun("auto", "R-"+st, "t", "", "", protocol.StatusPending, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.db.Exec(`UPDATE runs SET status=? WHERE id=?`, st, run.ID); err != nil {
			t.Fatal(err)
		}
		code, body := e.postAs("admin", "/api/runs/"+run.ID+"/repo", protocol.SetRepoRequest{Repo: "app"})
		wantCode, wantRepo, wantEvents := 409, "", 0
		if st == protocol.StatusPending || st == protocol.StatusQueued {
			wantCode, wantRepo, wantEvents = 204, "app", 1
		}
		e.expect(st, wantCode, code, body)
		if got, _ := e.s.store.GetRun(run.ID); got.Repo != wantRepo || got.Status != st {
			t.Fatalf("%s: run = %+v", st, got)
		}
		if n := e.repoSetEvents(run.ID); n != wantEvents {
			t.Fatalf("%s: %d repo events, want %d", st, n, wantEvents)
		}
	}
	code, body := e.postAs("admin", "/api/runs/run_missing/repo", protocol.SetRepoRequest{Repo: "app"})
	e.expect("missing", 404, code, body)
}

func TestSetRepoStoreFailure(t *testing.T) {
	e := newAPResultEnv(t)
	run, err := e.s.store.CreateRun("auto", "R-1", "t", "", "", protocol.StatusPending, nil)
	if err != nil {
		t.Fatal(err)
	}
	restore := e.failUpdates("runs")
	code, body := e.postAs("admin", "/api/runs/"+run.ID+"/repo", protocol.SetRepoRequest{Repo: "app"})
	restore()
	e.expect("injected failure", 500, code, body)
	if got, _ := e.s.store.GetRun(run.ID); got.Repo != "" {
		t.Fatalf("repo changed by failed update: %+v", got)
	}
	if n := e.repoSetEvents(run.ID); n != 0 {
		t.Fatalf("%d repo events after failure", n)
	}
}
