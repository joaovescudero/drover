package store

import (
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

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
			a, err := s.CreateRun(NewRun{Project: "p", Task: model.Task{Key: "T-1", Title: "a"}, Status: model.StatusQueued})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreateRun(NewRun{Project: "p", Task: model.Task{Key: "T-2", Title: "b"}, Status: model.StatusQueued}); err != nil {
				t.Fatal(err)
			}
			max := map[string]int{"p": 1}
			if got, err := s.Lease("w1", "", []string{"p"}, time.Minute, 0, max, Yield{}); err != nil || got == nil || got.ID != a.ID {
				t.Fatalf("lease = %v %v", got, err)
			}
			if err := s.UpdateRun(a.ID, "w1", protocol.RunUpdate{Status: model.StatusRunning, CurrentStep: "implement", WaitingFor: tc.waitingFor}); err != nil {
				t.Fatal(err)
			}
			got, err := s.Lease("w1", "", []string{"p"}, time.Minute, 0, max, Yield{})
			if err != nil {
				t.Fatal(err)
			}
			if (got != nil) != tc.leased {
				t.Fatalf("second lease = %v, want leased=%v", got, tc.leased)
			}
		})
	}
}
