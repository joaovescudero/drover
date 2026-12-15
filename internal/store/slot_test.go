package store

import (
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// #251: a run waiting for a free agent slot on its host (waiting_for=slot)
// still counts for intake.max_concurrent; one parked on a person does not.
func TestLeaseMaxConcurrentCountsSlotWait(t *testing.T) {
	for _, tc := range []struct {
		waitingFor string
		leased     bool
	}{
		{"", false},
		{"slot", false},
		{"approval", true},
		{"quota", true},
	} {
		t.Run("waiting_for="+tc.waitingFor, func(t *testing.T) {
			s := openTest(t)
			defer s.Close()
			a, err := s.CreateRun("p", "T-1", "a", "", "", protocol.StatusQueued, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreateRun("p", "T-2", "b", "", "", protocol.StatusQueued, nil); err != nil {
				t.Fatal(err)
			}
			max := map[string]int{"p": 1}
			if got, err := s.Lease("w1", "", []string{"p"}, time.Minute, 0, max); err != nil || got == nil || got.ID != a.ID {
				t.Fatalf("lease = %v %v", got, err)
			}
			if err := s.UpdateRun(a.ID, "w1", protocol.RunUpdate{Status: protocol.StatusRunning, CurrentStep: "implement", WaitingFor: tc.waitingFor}); err != nil {
				t.Fatal(err)
			}
			got, err := s.Lease("w1", "", []string{"p"}, time.Minute, 0, max)
			if err != nil {
				t.Fatal(err)
			}
			if (got != nil) != tc.leased {
				t.Fatalf("second lease = %v, want leased=%v", got, tc.leased)
			}
		})
	}
}
