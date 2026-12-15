package store

import (
	"errors"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// leaseTo moves a queued run to running under workerID the way Lease does,
// without going through Lease's worker/project selection (these tests are
// about status transitions, not about which worker gets a run).
func leaseTo(t *testing.T, s *Store, id, workerID string) {
	t.Helper()
	now := time.Now()
	res, err := s.db.Exec(`UPDATE runs SET status='running', waiting_for='', worker_id=?, lease_until=?, updated_at=? WHERE id=? AND status='queued'`,
		workerID, now.Add(time.Minute).UnixMilli(), now.UnixMilli(), id)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("lease %s: run not queued", id)
	}
}

// TestSetStatusCAS: admin transitions only apply from the expected statuses;
// a run that moved on (leased) is left untouched.
func TestSetStatusCAS(t *testing.T) {
	s := openTest(t)
	idle := []string{protocol.StatusPending, protocol.StatusQueued}

	p, err := s.CreateRun("acme", "A-1", "t", "", "", protocol.StatusPending, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(p.ID, []string{protocol.StatusPending}, protocol.StatusQueued, "", ""); err != nil {
		t.Fatalf("pending->queued: %v", err)
	}
	if got, _ := s.GetRun(p.ID); got.Status != protocol.StatusQueued {
		t.Fatalf("status = %s", got.Status)
	}

	leaseTo(t, s, p.ID, "w1")
	before, _ := s.GetRun(p.ID)
	if err := s.SetStatus(p.ID, idle, protocol.StatusCancelled, "x", "cancelled"); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict err = %v", err)
	}
	after, _ := s.GetRun(p.ID)
	if after.Status != protocol.StatusRunning || after.WorkerID != "w1" || after.StartStep != before.StartStep || after.Message != before.Message {
		t.Fatalf("row changed: before %+v after %+v", before, after)
	}

	if err := s.SetStatus("nope", idle, protocol.StatusCancelled, "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("not found err = %v", err)
	}
}

// TestRetryAtomic: RetryRun only requeues terminal runs and only then clears the
// cancel flag.
func TestRetryAtomic(t *testing.T) {
	s := openTest(t)
	r, err := s.CreateRun("acme", "A-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	leaseTo(t, s, r.ID, "w1")
	if err := s.Cancel(r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetryRun(r.ID, "build"); !errors.Is(err, ErrConflict) {
		t.Fatalf("retry running err = %v", err)
	}
	if c, _ := s.Control(r.ID); !c.Cancelled {
		t.Fatal("failed retry cleared the cancel flag")
	}
	if got, _ := s.GetRun(r.ID); got.Status != protocol.StatusRunning || got.StartStep != "" {
		t.Fatalf("after failed retry: %+v", got)
	}

	if err := s.UpdateRun(r.ID, "w1", protocol.RunUpdate{Status: protocol.StatusCancelled}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetryRun(r.ID, "build"); err != nil {
		t.Fatalf("retry terminal: %v", err)
	}
	if c, _ := s.Control(r.ID); c.Cancelled {
		t.Fatal("retry kept the cancel flag")
	}
	if got, _ := s.GetRun(r.ID); got.Status != protocol.StatusQueued || got.StartStep != "build" || got.Message != "retry" {
		t.Fatalf("after retry: %+v", got)
	}
	if _, err := s.RetryRun("nope", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retry unknown err = %v", err)
	}
}
