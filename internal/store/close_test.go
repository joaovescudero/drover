package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"

	_ "modernc.org/sqlite"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// failedRun creates a run and moves it to failed (with an optional PR).
func failedRun(t *testing.T, s *Store, key, prURL string) *protocol.Run {
	t.Helper()
	r, err := s.CreateRun("p", key, "t", "", "app", protocol.StatusRunning, nil)
	if err != nil || r == nil {
		t.Fatal(r, err)
	}
	if _, err := s.db.Exec(`UPDATE runs SET status='failed', pr_url=?, worker_id='w0', state='{"repo":"app","notes":[{"kind":"x","what":"old"}]}' WHERE id=?`, prURL, r.ID); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCloseRun(t *testing.T) {
	s := openTest(t)
	r := failedRun(t, s, "T-1", "https://github.com/a/b/pull/12")
	if err := s.CloseRun(r.ID, "obsolete", true, true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRun(r.ID)
	if got.Status != protocol.StatusFailed || got.ClosedAt == nil || got.CloseStatus != protocol.ClosePending || got.CloseComment != "obsolete" {
		t.Fatalf("closed run = %+v", got)
	}
	if err := s.CloseRun(r.ID, "again", true, true); !errors.Is(err, ErrNotClosable) {
		t.Fatalf("second close err = %v", err)
	}
	if err := s.CloseRun("nope", "", true, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing err = %v", err)
	}
	ok, _ := s.CreateRun("p", "T-2", "t", "", "", protocol.StatusQueued, nil)
	if err := s.CloseRun(ok.ID, "", true, true); !errors.Is(err, ErrNotClosable) {
		t.Fatalf("queued close err = %v", err)
	}
	c, _ := s.StatusCounts("p")
	if c["closed"] != 1 || c["failed"] != 0 || c["queued"] != 1 {
		t.Fatalf("counts = %v", c)
	}
	// nothing external: internal task / no tracker, and no PR (or keep it)
	r2 := failedRun(t, s, "IN-1", "")
	if err := s.CloseRun(r2.ID, "", true, false); err != nil {
		t.Fatal(err)
	}
	r3 := failedRun(t, s, "IN-2", "https://github.com/a/b/pull/3")
	if err := s.CloseRun(r3.ID, "", false, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{r2.ID, r3.ID} {
		if got, _ := s.GetRun(id); got.CloseStatus != protocol.CloseSkipped {
			t.Fatalf("%s close status = %q", id, got.CloseStatus)
		}
	}
	// a PR alone is enough to need a worker
	r4 := failedRun(t, s, "IN-3", "https://github.com/a/b/pull/4")
	if err := s.CloseRun(r4.ID, "", true, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(r4.ID); got.CloseStatus != protocol.ClosePending {
		t.Fatalf("PR-only close status = %q", got.CloseStatus)
	}
}

func TestClaimFinishAndRetryClose(t *testing.T) {
	s := openTest(t)
	r := failedRun(t, s, "T-1", "https://github.com/a/b/pull/12")
	other := failedRun(t, s, "T-9", "")
	if err := s.CloseRun(r.ID, "why", true, true); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.HasPendingCloses([]string{"p"}); !ok {
		t.Fatal("want pending closes")
	}
	if jobs, _ := s.ClaimCloses("w1", []string{"other"}); len(jobs) != 0 {
		t.Fatalf("other project claimed %d", len(jobs))
	}
	jobs, err := s.ClaimCloses("w1", []string{"p"})
	if err != nil || len(jobs) != 1 || jobs[0].Run.ID != r.ID || !jobs[0].ClosePR || jobs[0].Run.State == nil {
		t.Fatalf("claim = %+v %v", jobs, err)
	}
	if jobs, _ := s.ClaimCloses("w2", []string{"p"}); len(jobs) != 0 {
		t.Fatal("live lease must not be stolen")
	}
	if ok, _ := s.HasPendingCloses([]string{"p"}); ok {
		t.Fatal("no pending close while claimed")
	}
	if !s.ClosingBy(r.ID, "w1") || s.ClosingBy(r.ID, "w2") || s.ClosingBy(other.ID, "w1") {
		t.Fatal("ClosingBy")
	}
	// lease expires: another worker of the project takes it
	s.db.Exec(`UPDATE runs SET close_lease_until=? WHERE id=?`, time.Now().Add(-time.Second).UnixMilli(), r.ID)
	jobs, _ = s.ClaimCloses("w2", []string{"p"})
	if len(jobs) != 1 {
		t.Fatal("expired lease not re-claimed")
	}
	if err := s.FinishClose(r.ID, "w1", true, "", nil, nil); err == nil {
		t.Fatal("stale worker finished the close")
	}
	if err := s.FinishClose(r.ID, "w2", false, "boom", nil,
		[]string{protocol.CloseStepTaskComment, protocol.CloseStepTransition, protocol.CloseStepPRComment}); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRun(r.ID)
	if got.CloseStatus != protocol.CloseFailed || got.CloseError != "boom" || got.ClosedAt == nil {
		t.Fatalf("failed close = %+v", got)
	}
	if err := s.RetryClose(other.ID); !errors.Is(err, ErrNotClosable) {
		t.Fatalf("retry of an open run: %v", err)
	}
	if err := s.RetryClose(r.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryClose(r.ID); !errors.Is(err, ErrNotClosable) {
		t.Fatalf("double retry: %v", err)
	}
	got, _ = s.GetRun(r.ID)
	if got.CloseStatus != protocol.ClosePending || got.CloseError != "" {
		t.Fatalf("retried close = %+v", got)
	}
	jobs, _ = s.ClaimCloses("w1", []string{"p"})
	if len(jobs) != 1 {
		t.Fatal("retried close not claimable")
	}
	// the steps finished by the failed attempt come back with the job
	if got := strings.Join(jobs[0].Done, ","); got != "task_comment,transition,pr_comment" {
		t.Fatalf("retried job done = %q", got)
	}
	s.RenewCloses("w1", []string{r.ID})
	notes := []protocol.Note{{Kind: "task_comments", What: "comment on T-1", Content: "hi"}}
	// the worker reports fewer steps than stored: none is lost
	if err := s.FinishClose(r.ID, "w1", true, "", notes, []string{protocol.CloseStepPRClosed, protocol.CloseStepTransition}); err != nil {
		t.Fatal(err)
	}
	if got := closeDone(t, s, r.ID); got != "task_comment,transition,pr_comment,pr_closed" {
		t.Fatalf("close_done = %q", got)
	}
	got, _ = s.GetRun(r.ID)
	var st struct {
		Repo  string          `json:"repo"`
		Notes []protocol.Note `json:"notes"`
	}
	json.Unmarshal(got.State, &st)
	if got.CloseStatus != protocol.CloseDone || st.Repo != "app" || len(st.Notes) != 2 || st.Notes[1].Content != "hi" {
		t.Fatalf("done = %+v state=%s", got, got.State)
	}
}

// TestRetryRunClearsClose: a retried closed run is a normal run again, and a
// close job whose lease expired can no longer finish.
func TestRetryRunClearsClose(t *testing.T) {
	s := openTest(t)
	r := failedRun(t, s, "T-1", "https://github.com/a/b/pull/12")
	s.CloseRun(r.ID, "why", true, true)
	s.ClaimCloses("w1", []string{"p"})
	if err := s.FinishClose(r.ID, "w1", false, "boom", nil, []string{protocol.CloseStepTaskComment}); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryClose(r.ID); err != nil {
		t.Fatal(err)
	}
	s.ClaimCloses("w1", []string{"p"})
	if got := closeDone(t, s, r.ID); got != "task_comment" {
		t.Fatalf("close_done before retry = %q", got)
	}
	s.db.Exec(`UPDATE runs SET close_lease_until=1 WHERE id=?`, r.ID) // worker stopped renewing
	if _, err := s.RetryRun(r.ID, "@start"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRun(r.ID)
	if got.Status != protocol.StatusQueued || got.ClosedAt != nil || got.CloseStatus != "" || got.CloseComment != "" {
		t.Fatalf("retried = %+v", got)
	}
	var pr int
	var cw string
	s.db.QueryRow(`SELECT close_pr, close_worker FROM runs WHERE id=?`, r.ID).Scan(&pr, &cw)
	if pr != 0 || cw != "" {
		t.Fatalf("close_pr=%d close_worker=%q", pr, cw)
	}
	if got := closeDone(t, s, r.ID); got != "" {
		t.Fatalf("close_done after retry = %q", got)
	}
	if err := s.FinishClose(r.ID, "w1", true, "", nil, []string{protocol.CloseStepPRClosed}); err == nil {
		t.Fatal("finish after retry must be ignored")
	}
	if got := closeDone(t, s, r.ID); got != "" {
		t.Fatalf("close_done after ignored finish = %q", got)
	}
	if err := s.CloseRun(r.ID, "", true, true); !errors.Is(err, ErrNotClosable) {
		t.Fatalf("close of a queued run: %v", err)
	}
	// the run fails again and is closed afresh: every step is redone
	s.db.Exec(`UPDATE runs SET status='failed', close_done='task_comment' WHERE id=?`, r.ID)
	if err := s.CloseRun(r.ID, "", true, true); err != nil {
		t.Fatal(err)
	}
	jobs, _ := s.ClaimCloses("w1", []string{"p"})
	if len(jobs) != 1 || len(jobs[0].Done) != 0 {
		t.Fatalf("fresh close jobs = %+v", jobs)
	}
}

func closeDone(t *testing.T, s *Store, id string) string {
	t.Helper()
	var d string
	if err := s.db.QueryRow(`SELECT close_done FROM runs WHERE id=?`, id).Scan(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestRetryRunBlockedWhileClosing: a run whose close job a worker holds with
// a live lease is not retried (nothing changes); once the job finishes, done
// or failed, the retry goes through and clears close_*.
func TestRetryRunBlockedWhileClosing(t *testing.T) {
	for _, ok := range []bool{true, false} {
		s := openTest(t)
		r := failedRun(t, s, "T-1", "https://github.com/a/b/pull/12")
		if err := s.CloseRun(r.ID, "why", true, true); err != nil {
			t.Fatal(err)
		}
		if jobs, err := s.ClaimCloses("w1", []string{"p"}); err != nil || len(jobs) != 1 {
			t.Fatal(jobs, err)
		}
		s.Decide(protocol.Decision{RunID: r.ID, Key: "review#1", Approved: true})
		s.Cancel(r.ID)
		s.db.Exec(`UPDATE runs SET start_step='build' WHERE id=?`, r.ID)
		if _, err := s.RetryRun(r.ID, "@start"); !errors.Is(err, ErrCloseInProgress) {
			t.Fatalf("retry while closing: %v", err)
		}
		got, _ := s.GetRun(r.ID)
		var cw, start string
		var decisions, cancels int
		s.db.QueryRow(`SELECT close_worker, start_step FROM runs WHERE id=?`, r.ID).Scan(&cw, &start)
		s.db.QueryRow(`SELECT COUNT(*) FROM decisions WHERE run_id=?`, r.ID).Scan(&decisions)
		s.db.QueryRow(`SELECT COUNT(*) FROM cancels WHERE run_id=?`, r.ID).Scan(&cancels)
		if got.Status != protocol.StatusFailed || got.CloseStatus != protocol.CloseProcessing || got.ClosedAt == nil ||
			cw != "w1" || start != "build" || decisions != 1 || cancels != 1 {
			t.Fatalf("blocked retry changed the run: %+v worker=%q start=%q decisions=%d cancels=%d", got, cw, start, decisions, cancels)
		}
		if err := s.FinishClose(r.ID, "w1", ok, "boom", nil, nil); err != nil {
			t.Fatal(err)
		}
		if n, err := s.RetryRun(r.ID, "@start"); err != nil || n != 1 {
			t.Fatalf("retry after finish (ok=%v): %d %v", ok, n, err)
		}
		got, _ = s.GetRun(r.ID)
		s.db.QueryRow(`SELECT close_worker FROM runs WHERE id=?`, r.ID).Scan(&cw)
		if got.Status != protocol.StatusQueued || got.ClosedAt != nil || got.CloseStatus != "" || got.CloseError != "" || cw != "" {
			t.Fatalf("retried (ok=%v) = %+v worker=%q", ok, got, cw)
		}
	}
	if _, err := openTest(t).RetryRun("nope", "@start"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing run: %v", err)
	}
}

// TestRetryRunCloseStates: closes no worker holds (pending, skipped, an
// expired lease) do not block a retry.
func TestRetryRunCloseStates(t *testing.T) {
	s := openTest(t)
	pending := failedRun(t, s, "T-1", "https://github.com/a/b/pull/12")
	s.CloseRun(pending.ID, "why", true, true)
	skipped := failedRun(t, s, "T-2", "")
	s.CloseRun(skipped.ID, "why", true, false)
	plain := failedRun(t, s, "T-3", "")
	if got, _ := s.GetRun(skipped.ID); got.CloseStatus != protocol.CloseSkipped {
		t.Fatalf("skipped = %+v", got)
	}
	if got, _ := s.GetRun(pending.ID); got.CloseStatus != protocol.ClosePending {
		t.Fatalf("pending = %+v", got)
	}
	for _, id := range []string{pending.ID, skipped.ID, plain.ID} {
		if _, err := s.RetryRun(id, "@start"); err != nil {
			t.Fatal(id, err)
		}
		if got, _ := s.GetRun(id); got.Status != protocol.StatusQueued || got.ClosedAt != nil || got.CloseStatus != "" {
			t.Fatalf("retried = %+v", got)
		}
	}
	if jobs, _ := s.ClaimCloses("w1", []string{"p"}); len(jobs) != 0 {
		t.Fatalf("retried run still claimable: %+v", jobs)
	}
}

// TestCloseMigration: an existing database without the close columns opens
// and keeps its runs.
func TestCloseMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.sqlite")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE runs (id TEXT PRIMARY KEY, project TEXT NOT NULL, task_key TEXT NOT NULL,
		task_title TEXT NOT NULL DEFAULT '', task_url TEXT NOT NULL DEFAULT '', repo TEXT NOT NULL DEFAULT '', status TEXT NOT NULL,
		current_step TEXT NOT NULL DEFAULT '', waiting_for TEXT NOT NULL DEFAULT '', message TEXT NOT NULL DEFAULT '',
		worker_id TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '', pr_url TEXT NOT NULL DEFAULT '',
		cost_usd REAL NOT NULL DEFAULT 0, state TEXT NOT NULL DEFAULT '', start_step TEXT NOT NULL DEFAULT '',
		task_json TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, lease_until INTEGER NOT NULL DEFAULT 0);
		INSERT INTO runs (id, project, task_key, status, message, created_at, updated_at) VALUES ('r1','p','T-1','failed','boom',1,1);`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.GetRun("r1")
	if err != nil || got.Message != "boom" || got.ClosedAt != nil || got.CloseStatus != "" {
		t.Fatalf("migrated = %+v %v", got, err)
	}
	if err := s.CloseRun("r1", "", true, true); err != nil {
		t.Fatal(err)
	}
	if got := closeDone(t, s, "r1"); got != "" {
		t.Fatalf("migrated close_done = %q", got)
	}
}
