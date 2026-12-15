package store

import (
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// Initech #2184/#2186: runs last executed on mac were retried after mac left
// the project's hosts. They stayed sticky to mac, an online worker that never
// asks for the project again, and waited 2h queued. A run sticky to a worker
// in Yield.Unassigned for its project is free for any worker.
func TestLeaseRunStickyToUnassignedWorker(t *testing.T) {
	s := openTest(t)
	r, err := s.CreateRun("acme", "T-1", "a", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Lease("mac", "", []string{"acme"}, time.Minute, time.Hour, nil); err != nil || got == nil {
		t.Fatalf("mac lease = %v %v", got, err)
	}
	if err := s.UpdateRun(r.ID, "mac", protocol.RunUpdate{Status: protocol.StatusFailed, CurrentStep: "implement"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetryRun(r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Heartbeat("mac", protocol.HeartbeatRequest{}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Lease("other", "", []string{"acme"}, time.Minute, time.Hour, nil); err != nil || got != nil {
		t.Fatalf("sticky run leased by other while mac serves acme: %v %v", got, err)
	}
	y := Yield{Unassigned: map[string][]string{"acme": {"mac"}, "else": {"other"}}}
	got, err := s.LeaseYielding("other", "", []string{"acme"}, time.Minute, time.Hour, nil, y)
	if err != nil || got == nil || got.ID != r.ID || got.WorkerID != "other" {
		t.Fatalf("lease once mac left acme = %+v %v", got, err)
	}
}
