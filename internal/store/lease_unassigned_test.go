package store

import (
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

func TestLeaseRunStickyToUnassignedWorker(t *testing.T) {
	s := openTest(t)
	r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "T-1", Title: "a"}, Status: model.StatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Lease("mac", "", []string{"acme"}, time.Minute, time.Hour, nil, Yield{}); err != nil || got == nil {
		t.Fatalf("mac lease = %v %v", got, err)
	}
	if err := s.UpdateRun(r.ID, "mac", protocol.RunUpdate{Status: model.StatusFailed, CurrentStep: "implement"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetryRun(r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Heartbeat("mac", protocol.HeartbeatRequest{}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Lease("other", "", []string{"acme"}, time.Minute, time.Hour, nil, Yield{}); err != nil || got != nil {
		t.Fatalf("sticky run leased by other while mac serves acme: %v %v", got, err)
	}
	y := Yield{Unassigned: map[string][]string{"acme": {"mac"}, "else": {"other"}}}
	got, err := s.Lease("other", "", []string{"acme"}, time.Minute, time.Hour, nil, y)
	if err != nil || got == nil || got.ID != r.ID || got.WorkerID != "other" {
		t.Fatalf("lease once mac left acme = %+v %v", got, err)
	}
}
