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

func labelsJSON(key string, labels ...string) []byte {
	b := fmt.Sprintf(`{"key":%q,"labels":[`, key)
	for i, l := range labels {
		if i > 0 {
			b += ","
		}
		b += fmt.Sprintf("%q", l)
	}
	return []byte(b + "]}")
}

// TestCreateRunRequiresOS: the os: label is stored on the run; an invalid or
// conflicting one creates the run failed (task) with an error event.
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
		r, err := s.CreateRun("p", key, "t", "", "", protocol.StatusQueued, labelsJSON(key, c.labels...))
		if err != nil || r == nil {
			t.Fatal(r, err)
		}
		if r.RequiresOS != c.want || r.Status != protocol.StatusQueued {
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
		r, _, err := s.CreateRunIfUnseen("p", key, "t", "", "", protocol.StatusQueued, labelsJSON(key, c.labels...))
		if err != nil || r == nil {
			t.Fatal(r, err)
		}
		if r.Status != protocol.StatusFailed || r.FailureKind != protocol.FailureTask || r.Message != c.msg || r.RequiresOS != "" {
			t.Errorf("%v: run = %+v", c.labels, r)
		}
		evs, _ := s.Events(r.ID, 0, 0)
		if len(evs) != 1 || evs[0].Kind != "error" || evs[0].Message != c.msg {
			t.Errorf("%v: events = %+v", c.labels, evs)
		}
		// still marked seen
		if first, _ := s.MarkSeen("p", key); first {
			t.Errorf("%v: task not marked seen", c.labels)
		}
	}
}

// TestLeaseRequiresOS: the lease matrix of worker OS x requires_os.
func TestLeaseRequiresOS(t *testing.T) {
	for _, c := range []struct {
		workerOS, label string
		leased          bool
	}{
		{"linux", "os:macos", false},
		{"darwin", "os:macos", true},
		{"Darwin", "os:darwin", true},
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
		r, err := s.CreateRun("p", "K-1", "t", "", "", protocol.StatusQueued, labelsJSON("K-1", labels...))
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Lease("w1", c.workerOS, []string{"p"}, time.Minute, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		if (got != nil) != c.leased || (got != nil && got.ID != r.ID) {
			t.Errorf("worker %q, label %q: leased %v, want %v", c.workerOS, c.label, got != nil, c.leased)
		}
	}
}

// TestLeaseRequiresOSNoStarvation: more than the candidate limit of runs
// for another OS ahead of it does not hide a run any worker may take.
func TestLeaseRequiresOSNoStarvation(t *testing.T) {
	s := openTest(t)
	for i := 0; i < 25; i++ {
		key := fmt.Sprintf("MAC-%d", i)
		if _, err := s.CreateRun("p", key, "t", "", "", protocol.StatusQueued, labelsJSON(key, "os:macos")); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(2 * time.Millisecond)
	free, err := s.CreateRun("p", "ANY-1", "t", "", "", protocol.StatusQueued, labelsJSON("ANY-1"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil)
	if err != nil || got == nil || got.ID != free.ID {
		t.Fatalf("lease = %+v, %v; want %s", got, err, free.ID)
	}
	if got, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil); got != nil {
		t.Fatalf("linux worker leased %+v", got)
	}
	if got, _ := s.Lease("mac", "darwin", []string{"p"}, time.Minute, 0, nil); got == nil || got.RequiresOS != "darwin" {
		t.Fatalf("darwin worker lease = %+v", got)
	}
}

// TestRequeueForOS: only the leasing worker of a running run may requeue
// it; the requeue clears the worker affinity and the lease.
func TestRequeueForOS(t *testing.T) {
	s := openTest(t)
	r, _ := s.CreateRun("p", "K-1", "t", "", "", protocol.StatusQueued, labelsJSON("K-1"))
	if got, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil); got == nil {
		t.Fatal("not leased")
	}
	if err := s.RequeueForOS(r.ID, "other", "darwin", true); !errors.Is(err, ErrNotLeased) {
		t.Fatalf("other worker: %v", err)
	}
	if err := s.RequeueForOS("missing", "lin", "darwin", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing run: %v", err)
	}
	// record only: stays running on the worker
	if err := s.RequeueForOS(r.ID, "lin", "linux", false); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(r.ID); got.Status != protocol.StatusRunning || got.RequiresOS != "linux" || got.WorkerID != "lin" {
		t.Fatalf("after record = %+v", got)
	}
	if err := s.RequeueForOS(r.ID, "lin", "darwin", true); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetRun(r.ID)
	if got.Status != protocol.StatusQueued || got.RequiresOS != "darwin" || got.WorkerID != "" || !got.LeaseUntil.IsZero() || got.WaitingFor != "" {
		t.Fatalf("after requeue = %+v", got)
	}
	evs, _ := s.Events(r.ID, 0, 0)
	if len(evs) != 1 || evs[0].Kind != "info" || evs[0].Message != "requires macOS worker; returned to the queue by lin" {
		t.Fatalf("events = %+v", evs)
	}
	// not running anymore
	if err := s.RequeueForOS(r.ID, "lin", "darwin", true); !errors.Is(err, ErrNotLeased) {
		t.Fatalf("queued run: %v", err)
	}
	if got, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil); got != nil {
		t.Fatal("linux worker leased the run again")
	}
	if got, _ := s.Lease("mac", "darwin", []string{"p"}, time.Minute, 0, nil); got == nil || got.ID != r.ID {
		t.Fatalf("darwin lease = %+v", got)
	}
}

// TestMigrateRequiresOS: an existing database gets the column with ”.
func TestMigrateRequiresOS(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db.sqlite")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := s.CreateRun("p", "K-1", "t", "", "", protocol.StatusQueued, labelsJSON("K-1", "os:macos"))
	if _, err := s.db.Exec(`ALTER TABLE runs DROP COLUMN requires_os`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.GetRun(r.ID)
	if err != nil || got.RequiresOS != "" {
		t.Fatalf("migrated run = %+v, %v", got, err)
	}
}

// TestQueueItemRequiresOS: a queue item labelled os:macos only starts on a
// darwin worker, the others run anywhere; a fresh tracker read refreshes the
// requirement of a run still queued.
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
	if r3.Status != protocol.StatusFailed || r3.FailureKind != protocol.FailureTask {
		t.Fatalf("invalid label run = %+v", r3)
	}
	if l, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil); l == nil || l.ID != r2.ID {
		t.Fatalf("linux lease = %+v", l)
	}
	if l, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil); l != nil {
		t.Fatalf("linux worker got %+v", l)
	}
	// The label changes on the tracker: the queued run follows it.
	mac.Task.Labels = []string{"os:linux"}
	bad.Task.Labels = nil
	snap.Children = []model.Child{mac, kid("2"), bad}
	if err := s.SyncQueue(q.ID, snap, cfg); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(r1.ID); r.RequiresOS != "linux" {
		t.Fatalf("after relabel = %+v", r)
	}
	if l, _ := s.Lease("lin", "linux", []string{"p"}, time.Minute, 0, nil); l == nil || l.ID != r1.ID {
		t.Fatalf("linux lease after relabel = %+v", l)
	}
}
