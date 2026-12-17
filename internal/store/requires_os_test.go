package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/queue"
)

func labeled(key string, labels ...string) model.Task {
	return model.Task{Key: key, Labels: labels}
}

func TestCreateRunRequiresOS(t *testing.T) {
	s := openTest(t)
	for _, c := range []struct {
		labels []string
		want   string
	}{
		{nil, ""},
		{[]string{"os:macos"}, "darwin"},
		{[]string{"OS:Darwin"}, "darwin"},
		{[]string{"os:linux", "bug"}, "linux"},
	} {
		key := fmt.Sprintf("K-%v", c.labels)
		r, err := s.CreateRun(NewRun{Project: "p", Task: labeled(key, c.labels...), Status: model.StatusQueued})
		if err != nil || r == nil {
			t.Fatal(r, err)
		}
		if r.RequiresOS != c.want || r.Status != model.StatusQueued {
			t.Errorf("%v: run = %+v", c.labels, r)
		}
	}
	for _, c := range []struct {
		labels []string
		msg    string
	}{
		{[]string{"os:windows"}, "label os:windows not supported (use os:macos or os:linux)"},
		{[]string{"os:foo"}, "label os:foo not supported (use os:macos or os:linux)"},
		{[]string{"os:macos", "os:linux"}, "conflicting os: labels (os:macos, os:linux)"},
	} {
		key := fmt.Sprintf("BAD-%v", c.labels)
		r, err := s.CreateRunIfUnseen(NewRun{Project: "p", Task: labeled(key, c.labels...), Status: model.StatusQueued})
		if err != nil || r == nil {
			t.Fatal(r, err)
		}
		if r.Status != model.StatusFailed || r.FailureKind != protocol.FailureTask || r.Message != c.msg || r.RequiresOS != "" {
			t.Errorf("%v: run = %+v", c.labels, r)
		}
		evs, _ := s.Events(r.ID, 0, 0)
		if len(evs) != 1 || evs[0].Kind != "error" || evs[0].Message != c.msg {
			t.Errorf("%v: events = %+v", c.labels, evs)
		}
		if again, err := s.CreateRunIfUnseen(NewRun{Project: "p", Task: labeled(key, c.labels...), Status: model.StatusQueued}); err != nil || again != nil {
			t.Errorf("%v: task not marked seen: %+v %v", c.labels, again, err)
		}
	}
}

func TestLeaseRequiresOS(t *testing.T) {
	for _, c := range []struct {
		workerOS, label string
		leased          bool
	}{
		{"linux", "os:macos", false},
		{"darwin", "os:macos", true},
		{"darwin", "OS:MacOS", true},
		{"linux", "os:linux", true},
		{"darwin", "os:linux", false},
		{"linux", "", true},
		{"darwin", "", true},
		{"", "", true},
		{"", "os:macos", false},
		{"", "os:linux", false},
	} {
		s := openTest(t)
		var labels []string
		if c.label != "" {
			labels = []string{c.label}
		}
		r, err := s.CreateRun(NewRun{Project: "p", Task: labeled("K-1", labels...), Status: model.StatusQueued})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Lease("w1", c.workerOS, []string{"p"}, time.Minute, 0, nil, Yield{})
		if err != nil {
			t.Fatal(err)
		}
		if (got != nil) != c.leased || (got != nil && got.ID != r.ID) {
			t.Errorf("worker %q, label %q: leased %v, want %v", c.workerOS, c.label, got != nil, c.leased)
		}
	}
}

func TestLeaseRequiresOSNoStarvation(t *testing.T) {
	s := openTest(t)
	for i := 0; i < 25; i++ {
		key := fmt.Sprintf("MAC-%d", i)
		if _, err := s.CreateRun(NewRun{Project: "p", Task: labeled(key, "os:macos"), Status: model.StatusQueued}); err != nil {
			t.Fatal(err)
		}
	}
	advance(s, 2*time.Millisecond)
	free, err := s.CreateRun(NewRun{Project: "p", Task: labeled("ANY-1"), Status: model.StatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil, Yield{})
	if err != nil || got == nil || got.ID != free.ID {
		t.Fatalf("lease = %+v, %v; want %s", got, err, free.ID)
	}
	if got, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil, Yield{}); got != nil {
		t.Fatalf("linux worker leased %+v", got)
	}
	if got, _ := s.Lease("mac", "darwin", []string{"p"}, time.Minute, 0, nil, Yield{}); got == nil || got.RequiresOS != "darwin" {
		t.Fatalf("darwin worker lease = %+v", got)
	}
}

func TestRequeueForOS(t *testing.T) {
	s := openTest(t)
	r, _ := s.CreateRun(NewRun{Project: "p", Task: labeled("K-1"), Status: model.StatusQueued})
	if got, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil, Yield{}); got == nil {
		t.Fatal("not leased")
	}
	if err := s.RequeueForOS(r.ID, "other", "darwin", true); !errors.Is(err, ErrNotLeased) {
		t.Fatalf("other worker: %v", err)
	}
	if err := s.RequeueForOS("missing", "lin", "darwin", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing run: %v", err)
	}
	if err := s.RequeueForOS(r.ID, "lin", "linux", false); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(r.ID); got.Status != model.StatusRunning || got.RequiresOS != "linux" || got.WorkerID != "lin" {
		t.Fatalf("after record = %+v", got)
	}
	if err := s.RequeueForOS(r.ID, "lin", "darwin", true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRun(r.ID)
	if got.Status != model.StatusQueued || got.RequiresOS != "darwin" || got.WorkerID != "" || !got.LeaseUntil.IsZero() || got.WaitingFor != "" {
		t.Fatalf("after requeue = %+v", got)
	}
	evs, _ := s.Events(r.ID, 0, 0)
	if len(evs) != 1 || evs[0].Kind != "info" || evs[0].Message != "requires macOS worker; returned to the queue by lin" {
		t.Fatalf("events = %+v", evs)
	}
	if err := s.RequeueForOS(r.ID, "lin", "darwin", true); !errors.Is(err, ErrNotLeased) {
		t.Fatalf("queued run: %v", err)
	}
	if got, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil, Yield{}); got != nil {
		t.Fatal("linux worker leased the run again")
	}
	if got, _ := s.Lease("mac", "darwin", []string{"p"}, time.Minute, 0, nil, Yield{}); got == nil || got.ID != r.ID {
		t.Fatalf("darwin lease = %+v", got)
	}
}

func TestMigrateRequiresOS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	s, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := s.CreateRun(NewRun{Project: "p", Task: labeled("K-1", "os:macos"), Status: model.StatusQueued})
	if _, err := s.db.Exec(`ALTER TABLE runs DROP COLUMN requires_os`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.GetRun(r.ID)
	if err != nil || got.RequiresOS != "" {
		t.Fatalf("migrated run = %+v, %v", got, err)
	}
}

func TestQueueItemRequiresOS(t *testing.T) {
	s := openTest(t)
	cfg := QueueConfig{}
	q, _, err := s.CreateQueue("p", "100", "", "", "", "adopted")
	if err != nil {
		t.Fatal(err)
	}
	mac, bad := kid("1"), kid("3")
	mac.Task.Labels = []string{"OS:MacOS"}
	bad.Task.Labels = []string{"os:windows"}
	snap := protocol.QueueSnapshot{Parent: model.Task{Key: "100"}, Children: []model.Child{mac, kid("2"), bad}}
	if err := s.SyncQueue(q.ID, snap, cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.ActQueue(q.ID, queue.ActionApprove, "", "ok", cfg); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetQueue(q.ID)
	runOf := map[string]string{}
	for _, it := range got.Items {
		runOf[it.Key] = it.RunID
	}
	r1, _ := s.GetRun(runOf["1"])
	r2, _ := s.GetRun(runOf["2"])
	r3, _ := s.GetRun(runOf["3"])
	if r1.RequiresOS != "darwin" || r2.RequiresOS != "" {
		t.Fatalf("runs = %+v / %+v", r1, r2)
	}
	if r3.Status != model.StatusFailed || r3.FailureKind != protocol.FailureTask {
		t.Fatalf("invalid label run = %+v", r3)
	}
	if l, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil, Yield{}); l == nil || l.ID != r2.ID {
		t.Fatalf("linux lease = %+v", l)
	}
	if l, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil, Yield{}); l != nil {
		t.Fatalf("linux worker got %+v", l)
	}
	mac.Task.Labels = []string{"os:linux"}
	bad.Task.Labels = nil
	snap.Children = []model.Child{mac, kid("2"), bad}
	if err := s.SyncQueue(q.ID, snap, cfg); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(r1.ID); r.RequiresOS != "linux" {
		t.Fatalf("after relabel = %+v", r)
	}
	if l, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil, Yield{}); l == nil || l.ID != r1.ID {
		t.Fatalf("linux lease after relabel = %+v", l)
	}
}
