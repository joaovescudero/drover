package store

import (
	"errors"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// The worker-facing finish/update functions return ErrNotFound only when the
// row is not claimed or leased by the caller; DB failures are other errors.

func TestUpdateRunNotLeased(t *testing.T) {
	s := openTest(t)
	r, err := s.CreateRun("p", "T-1", "t", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	up := protocol.RunUpdate{Status: protocol.StatusSucceeded}
	// queued (not running), unknown id
	for _, id := range []string{r.ID, "nope"} {
		if err := s.UpdateRun(id, "w1", up); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: err = %v, want ErrNotFound", id, err)
		}
	}
	if got, err := s.Lease("w1", "", []string{"p"}, time.Minute, 0, nil); err != nil || got == nil {
		t.Fatalf("lease = %v %v", got, err)
	}
	if err := s.UpdateRun(r.ID, "w2", up); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong worker: err = %v", err)
	}
	if err := s.UpdateRun(r.ID, "w1", up); err != nil {
		t.Fatal(err)
	}
	// terminal now: a repeated update is "not leased"
	if err := s.UpdateRun(r.ID, "w1", up); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeat: err = %v", err)
	}
	s.Close()
	if err := s.UpdateRun(r.ID, "w1", up); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("closed db: err = %v, want a non-ErrNotFound error", err)
	}
}

func TestFinishCloseNotClaimed(t *testing.T) {
	s := openTest(t)
	r := failedRun(t, s, "T-1", "https://github.com/a/b/pull/1")
	// not claimed yet (no close at all), unknown id
	for _, id := range []string{r.ID, "nope"} {
		if err := s.FinishClose(id, "w1", true, "", nil, nil); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: err = %v, want ErrNotFound", id, err)
		}
	}
	if err := s.CloseRun(r.ID, "", true, true); err != nil {
		t.Fatal(err)
	}
	if jobs, err := s.ClaimCloses("w1", []string{"p"}); err != nil || len(jobs) != 1 {
		t.Fatalf("claim = %v %v", jobs, err)
	}
	if err := s.FinishClose(r.ID, "w2", true, "", nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong worker: err = %v", err)
	}
	if err := s.FinishClose(r.ID, "w1", true, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishClose(r.ID, "w1", true, "", nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("already done: err = %v", err)
	}
	s.Close()
	if err := s.FinishClose(r.ID, "w1", true, "", nil, nil); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("closed db: err = %v, want a non-ErrNotFound error", err)
	}
}

func TestFinishIngestNotClaimed(t *testing.T) {
	s := openTest(t)
	in, err := s.CreateIngest("p", "t", "b", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	// pending (not processing), unknown id
	for _, id := range []string{in.ID, "nope"} {
		if err := s.FinishIngest(id, "w1", "K-1", "u", "", ""); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: err = %v, want ErrNotFound", id, err)
		}
	}
	if _, err := s.ClaimIngests("w1", []string{"p"}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishIngest(in.ID, "w2", "K-1", "u", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong worker: err = %v", err)
	}
	if err := s.FinishIngest(in.ID, "w1", "K-1", "u", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishIngest(in.ID, "w1", "K-1", "u", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("already done: err = %v", err)
	}
	s.Close()
	if err := s.FinishIngest(in.ID, "w1", "K-1", "u", "", ""); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("closed db: err = %v, want a non-ErrNotFound error", err)
	}
}

func TestFinishCycleNotClaimed(t *testing.T) {
	s := openTemp(t)
	if err := s.FinishCycle("nope", "w1", protocol.CycleDone, "", "", nil, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id: err = %v", err)
	}
	c, err := s.ClaimCycle("p", "w1", time.Minute)
	if err != nil || c == nil {
		t.Fatalf("claim = %v %v", c, err)
	}
	if err := s.FinishCycle(c.ID, "w2", protocol.CycleDone, "", "", nil, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong worker: err = %v", err)
	}
	if err := s.FinishCycle(c.ID, "w1", protocol.CycleFailed, "", "boom", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCycle(c.ID, "w1", protocol.CycleDone, "", "", nil, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("not running: err = %v", err)
	}
	s.Close()
	if err := s.FinishCycle(c.ID, "w1", protocol.CycleDone, "", "", nil, 0); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("closed db: err = %v, want a non-ErrNotFound error", err)
	}
}
