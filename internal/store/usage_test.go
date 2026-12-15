package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

func TestUsageRows(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	run, err := s.CreateRun("acme", "AC-1", "Login", "", "", protocol.StatusQueued, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE runs SET status='running', worker_id='w1' WHERE id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	call := protocol.UsageRecord{ID: "u1", Step: "implement", Provider: "claude-code", Model: "sonnet",
		InputTokens: 10, OutputTokens: 20, CacheReadTokens: 30, CacheWriteTokens: 40, CostUSD: 1.5, Measured: true, At: now}
	up := protocol.RunUpdate{Status: protocol.StatusRunning, CostUSD: 1.5, Calls: []protocol.UsageRecord{call}}
	// A resent update (worker retry) must not count the call twice.
	for i := 0; i < 2; i++ {
		if err := s.UpdateRun(run.ID, "w1", up); err != nil {
			t.Fatal(err)
		}
	}
	// A run from before capture: cost only, shows up as legacy.
	old, _ := s.CreateRun("acme", "AC-2", "Old", "", "", protocol.StatusQueued, nil)
	s.db.Exec(`UPDATE runs SET status='succeeded', worker_id='w2', cost_usd=3 WHERE id=?`, old.ID)
	// An autopilot cycle with calls, and one from before capture.
	c, err := s.ClaimCycle("acme", "w1", time.Minute)
	if err != nil || c == nil {
		t.Fatalf("claim: %v %v", c, err)
	}
	if err := s.AddCycleCalls(c.ID, "acme", "w1", []protocol.UsageRecord{{ID: "u2", Step: "autopilot", Provider: "claude-code",
		Model: "haiku", OutputTokens: 5, CostUSD: 0.1, Measured: true, At: now}}); err != nil {
		t.Fatal(err)
	}
	s.db.Exec(`UPDATE autopilot_cycles SET cost_usd=0.1, status='done' WHERE id=?`, c.ID)
	s.db.Exec(`INSERT INTO autopilot_cycles (id, project, status, worker_id, started_at, cost_usd) VALUES ('c-old','acme','done','w1',?,0.4)`, now.UnixMilli())

	rows, err := s.UsageRows(now.Add(-time.Hour), now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var measured, legacyRun, legacyCycle, cycle int
	for _, r := range rows {
		switch {
		case r.RunID == run.ID:
			measured++
			if r.Project != "acme" || r.WorkerID != "w1" || r.TaskKey != "AC-1" || r.Status != "running" || r.CacheWriteTokens != 40 || r.Legacy {
				t.Fatalf("measured row = %+v", r)
			}
		case r.RunID == old.ID:
			legacyRun++
			if !r.Legacy || r.CostUSD != 3 || r.WorkerID != "w2" || r.InputTokens != 0 {
				t.Fatalf("legacy run row = %+v", r)
			}
		case r.CycleID == c.ID:
			cycle++
			if r.Legacy || r.Model != "haiku" || r.Status != "done" {
				t.Fatalf("cycle row = %+v", r)
			}
		case r.CycleID == "c-old":
			legacyCycle++
			if !r.Legacy || r.CostUSD != 0.4 {
				t.Fatalf("legacy cycle row = %+v", r)
			}
		default:
			t.Fatalf("unexpected row %+v", r)
		}
	}
	if measured != 1 || legacyRun != 1 || cycle != 1 || legacyCycle != 1 {
		t.Fatalf("rows: measured=%d legacyRun=%d cycle=%d legacyCycle=%d", measured, legacyRun, cycle, legacyCycle)
	}
	// Out of range: nothing.
	if rows, _ := s.UsageRows(now.Add(time.Hour), now.Add(2*time.Hour)); len(rows) != 0 {
		t.Fatalf("out of range rows = %+v", rows)
	}
}

func TestPingSlots(t *testing.T) {
	s := openTest(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	rec := PingRecord{Subscription: "max", Slot: "2026-12-07 06:00", Project: "alpha", WorkerID: "w1", At: now, Result: protocol.PingSent}
	if ok, err := s.ClaimPingSlot(rec); !ok || err != nil {
		t.Fatal(ok, err)
	}
	rec.Project = "beta"
	if ok, _ := s.ClaimPingSlot(rec); ok {
		t.Fatal("same subscription and slot claimed twice")
	}
	if n, _ := s.FinishPings("max", "beta", protocol.PingResult{Result: protocol.PingOK}); n != 0 {
		t.Fatal("finished another project's ping")
	}
	if n, _ := s.FinishPings("max", "alpha", protocol.PingResult{Result: protocol.PingFailed, Detail: "boom", At: now.Add(time.Second)}); n != 1 {
		t.Fatal("not finished")
	}
	// only "sent" slots take a result
	if n, _ := s.FinishPings("max", "alpha", protocol.PingResult{Result: protocol.PingOK}); n != 0 {
		t.Fatal("finished twice")
	}
	last, err := s.LastPing("max")
	if err != nil || last.Result != protocol.PingFailed || last.Detail != "boom" || !last.At.Equal(now.Add(time.Second)) {
		t.Fatalf("last = %+v %v", last, err)
	}
	if l, _ := s.LastPing("other"); l != nil {
		t.Fatal(l)
	}
	if took, _ := s.TakePingRequest("alpha"); took {
		t.Fatal("no request yet")
	}
	s.RequestPing("alpha", now)
	s.RequestPing("alpha", now)
	if p, _ := s.PingRequested("alpha"); !p {
		t.Fatal("not pending")
	}
	if took, _ := s.TakePingRequest("alpha"); !took {
		t.Fatal("request lost")
	}
	if took, _ := s.TakePingRequest("alpha"); took {
		t.Fatal("request taken twice")
	}
}
