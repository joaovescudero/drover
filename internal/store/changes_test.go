package store

import (
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

func changesSince(t *testing.T, s *Store, after int64) []string {
	t.Helper()
	cs, err := s.Changes(after, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, c := range cs {
		out = append(out, c.Kind+":"+c.RefID)
	}
	return out
}

func lastChange(t *testing.T, s *Store) int64 {
	t.Helper()
	_, max, err := s.ChangeBounds()
	if err != nil {
		t.Fatal(err)
	}
	return max
}

func TestChangesRecordedByMutations(t *testing.T) {
	s := openTest(t)
	notified := 0
	s.onChange = func() { notified++ }

	expect := func(what string, after int64, want ...string) {
		t.Helper()
		got := changesSince(t, s, after)
		if len(got) != len(want) {
			t.Fatalf("%s: changes %v, want %v", what, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: changes %v, want %v", what, got, want)
			}
		}
	}
	r, err := s.CreateRun(NewRun{Project: "p", Task: model.Task{Key: "K-1"}, Status: model.StatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	expect("create", 0, "run:"+r.ID)
	if notified != 1 {
		t.Fatalf("notified %d", notified)
	}

	at := lastChange(t, s)
	if _, err := s.Lease("w1", "", []string{"p"}, time.Minute, time.Minute, nil, Yield{}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateRun(r.ID, "w1", protocol.RunUpdate{Status: model.StatusRunning, WaitingFor: "approval"}); err != nil {
		t.Fatal(err)
	}
	s.Decide(protocol.Decision{RunID: r.ID, Key: "k"})
	s.Decide(protocol.Decision{RunID: r.ID, Key: "k"})
	s.Cancel(r.ID)
	expect("lease/update/decide/cancel", at, "run:"+r.ID, "run:"+r.ID, "run:"+r.ID, "run:"+r.ID)

	at = lastChange(t, s)
	if err := s.SetStatus(r.ID, []string{model.StatusPending}, model.StatusQueued, ""); err == nil {
		t.Fatal("expected conflict")
	}
	expect("conflict", at)

	r2, _ := s.CreateRun(NewRun{Project: "p", Task: model.Task{Key: "K-2"}, Status: model.StatusQueued})
	s.Lease("w1", "", []string{"p"}, -time.Minute, time.Minute, nil, Yield{})
	s.db.Exec(`UPDATE runs SET lease_until=1 WHERE status='running'`)
	at = lastChange(t, s)
	n, err := s.RequeueExpired()
	if err != nil || n != 2 {
		t.Fatalf("requeue %d %v", n, err)
	}
	got := changesSince(t, s, at)
	if len(got) != 2 || got[0] == got[1] {
		t.Fatalf("requeue changes %v (%s %s)", got, r.ID, r2.ID)
	}

	at, before := lastChange(t, s), notified
	s.AddEvents(r.ID, []protocol.Event{{Kind: "info", Message: "x"}})
	expect("events", at)
	if notified != before+1 {
		t.Fatal("AddEvents did not notify")
	}
}

func TestHeartbeatChangesOnlyWhenRelevant(t *testing.T) {
	s := openTest(t)
	hb := protocol.HeartbeatRequest{Hostname: "h", Projects: []string{"p"}, Capacity: 1, Version: "v", Stats: &protocol.HostStats{Cores: 1}}
	if err := s.Heartbeat("w1", hb); err != nil {
		t.Fatal(err)
	}
	at := lastChange(t, s)
	if at == 0 {
		t.Fatal("first heartbeat recorded nothing")
	}
	hb.Stats = &protocol.HostStats{Cores: 1, Load1: 2}
	s.Heartbeat("w1", hb)
	if got := changesSince(t, s, at); len(got) != 0 {
		t.Fatalf("stats-only heartbeat: %v", got)
	}
	hb.Capacity = 2
	s.Heartbeat("w1", hb)
	if got := changesSince(t, s, at); len(got) != 1 || got[0] != "worker:w1" {
		t.Fatalf("capacity change: %v", got)
	}
	at = lastChange(t, s)
	s.db.Exec(`UPDATE workers SET last_seen=? WHERE id='w1'`, time.Now().Add(-time.Hour).UnixMilli())
	s.Heartbeat("w1", hb)
	if got := changesSince(t, s, at); len(got) != 1 {
		t.Fatalf("back online: %v", got)
	}
	at = lastChange(t, s)
	now := time.Now()
	if n, err := s.MarkWorkersOffline(now.Add(-time.Minute), now.Add(time.Second)); err != nil || n != 1 {
		t.Fatalf("offline %d %v", n, err)
	}
	if n, _ := s.MarkWorkersOffline(now.Add(time.Second), now.Add(time.Minute)); n != 0 {
		t.Fatalf("offline twice: %d", n)
	}
}

func TestHeartbeatUsesSharedOnlineWindow(t *testing.T) {
	s := openTest(t)
	hb := protocol.HeartbeatRequest{Hostname: "h", Projects: []string{"p"}, Capacity: 1, Version: "v"}
	if err := s.Heartbeat("w1", hb); err != nil {
		t.Fatal(err)
	}
	at := lastChange(t, s)
	s.db.Exec(`UPDATE workers SET last_seen=? WHERE id='w1'`, time.Now().Add(-protocol.WorkerOnlineWindow+5*time.Second).UnixMilli())
	s.Heartbeat("w1", hb)
	if got := changesSince(t, s, at); len(got) != 0 {
		t.Fatalf("inside window: %v", got)
	}
	s.db.Exec(`UPDATE workers SET last_seen=? WHERE id='w1'`, time.Now().Add(-protocol.WorkerOnlineWindow-time.Second).UnixMilli())
	s.Heartbeat("w1", hb)
	if got := changesSince(t, s, at); len(got) != 1 || got[0] != "worker:w1" {
		t.Fatalf("outside window: %v", got)
	}
}

func TestPruneChangesAndBounds(t *testing.T) {
	s := openTest(t)
	if min, max, _ := s.ChangeBounds(); min != 1 || max != 0 {
		t.Fatalf("empty bounds %d %d", min, max)
	}
	for i := 0; i < 10; i++ {
		s.CreateRun(NewRun{Project: "p", Task: model.Task{Key: string(rune('A' + i))}, Status: model.StatusQueued})
	}
	if n, err := s.PruneChanges(time.Hour, 4); err != nil || n != 6 {
		t.Fatalf("prune rows: %d %v", n, err)
	}
	if min, max, _ := s.ChangeBounds(); min != 7 || max != 10 {
		t.Fatalf("bounds %d %d", min, max)
	}
	s.db.Exec(`UPDATE changes SET ts=1 WHERE seq<9`)
	if n, _ := s.PruneChanges(time.Hour, 0); n != 2 {
		t.Fatalf("prune age: %d", n)
	}
	s.PruneChanges(time.Nanosecond, 0)
	advance(s, time.Millisecond)
	s.PruneChanges(time.Nanosecond, 0)
	if min, max, _ := s.ChangeBounds(); min != 11 || max != 10 {
		t.Fatalf("after full prune %d %d", min, max)
	}
	if c, _ := s.CountChanges(0); c != 0 {
		t.Fatalf("count %d", c)
	}
}
