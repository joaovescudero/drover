package store

import (
	"errors"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

func leaseTo(t *testing.T, s *Store, id, workerID string) {
	t.Helper()
	got, err := s.Lease(workerID, "", []string{"acme"}, time.Minute, 0, nil, Yield{})
	if err != nil || got == nil || got.ID != id {
		t.Fatalf("lease %s = %+v, %v", id, got, err)
	}
}

func TestSetStatusCAS(t *testing.T) {
	s := openTest(t)
	idle := []string{model.StatusPending, model.StatusQueued}

	p, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusPending})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(p.ID, []string{model.StatusPending}, model.StatusQueued, ""); err != nil {
		t.Fatalf("pending->queued: %v", err)
	}
	if got, _ := s.GetRun(p.ID); got.Status != model.StatusQueued {
		t.Fatalf("status = %s", got.Status)
	}

	leaseTo(t, s, p.ID, "w1")
	before, _ := s.GetRun(p.ID)
	if err := s.SetStatus(p.ID, idle, model.StatusCancelled, "cancelled"); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict err = %v", err)
	}
	after, _ := s.GetRun(p.ID)
	if after.Status != model.StatusRunning || after.WorkerID != "w1" || after.StartStep != before.StartStep || after.Message != before.Message {
		t.Fatalf("row changed: before %+v after %+v", before, after)
	}

	if err := s.SetStatus("nope", idle, model.StatusCancelled, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("not found err = %v", err)
	}
}

func TestRetryAtomic(t *testing.T) {
	s := openTest(t)
	r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusQueued})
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
	if got, _ := s.GetRun(r.ID); got.Status != model.StatusRunning || got.StartStep != "" {
		t.Fatalf("after failed retry: %+v", got)
	}

	if err := s.UpdateRun(r.ID, "w1", protocol.RunUpdate{Status: model.StatusCancelled}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetryRun(r.ID, "build"); err != nil {
		t.Fatalf("retry terminal: %v", err)
	}
	if c, _ := s.Control(r.ID); c.Cancelled {
		t.Fatal("retry kept the cancel flag")
	}
	if got, _ := s.GetRun(r.ID); got.Status != model.StatusQueued || got.StartStep != "build" || got.Message != "retry" {
		t.Fatalf("after retry: %+v", got)
	}
	if _, err := s.RetryRun("nope", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retry unknown err = %v", err)
	}
}

func TestCancelOnlyWhileRunning(t *testing.T) {
	s := openTest(t)
	r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusFailed})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Cancel(r.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancel finished run: %v", err)
	}
	if c, err := s.Control(r.ID); err != nil || c.Cancelled {
		t.Fatalf("finished run got a cancel: %+v %v", c, err)
	}
	if err := s.Cancel("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancel missing run: %v", err)
	}
}
