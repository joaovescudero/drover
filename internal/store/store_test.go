package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

func TestSchemaKeepsIndexText(t *testing.T) {
	for _, want := range []string{
		"WHERE status IN ('pending','queued','running');",
		"WHERE state NOT IN ('done','cancelled');",
		"WHERE status='running';",
	} {
		if !strings.Contains(schema+queueSchema+autopilotSchema, want) {
			t.Errorf("schema lost %q", want)
		}
	}
}

func TestActiveRunPerTask(t *testing.T) {
	s := openTest(t)
	first, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusPending}); !errors.Is(err, ErrActiveRun) || r != nil {
		t.Fatalf("second active run = %v, %v", r, err)
	}
	if got, err := s.ActiveRunForTask("acme", "A-1"); err != nil || got.ID != first.ID {
		t.Fatalf("active run = %v, %v", got, err)
	}
	if err := s.SetStatus(first.ID, anyStatus, model.StatusFailed, ""); err != nil {
		t.Fatal(err)
	}
	second, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusPending})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(first.ID, anyStatus, model.StatusQueued, ""); !errors.Is(err, ErrActiveRun) {
		t.Fatalf("requeue beside %s: err = %v, want ErrActiveRun", second.ID, err)
	}
}

func TestAttachmentCRUD(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	data := []byte("\x89PNG\r\n\x1a\nfake")
	a, err := s.CreateAttachment("acme", "image-1.png", "image/png", data)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^att_[A-Za-z0-9_-]+$`).MatchString(a.ID) || a.Size != int64(len(data)) {
		t.Fatalf("attachment = %+v", a)
	}
	got, b, err := s.GetAttachment(a.ID)
	if err != nil || !bytes.Equal(b, data) || got.Project != "acme" || got.Name != "image-1.png" || got.Mime != "image/png" {
		t.Fatalf("get = %+v %q %v", got, b, err)
	}
	if _, _, err := s.GetAttachment("att_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing err = %v", err)
	}
}

func TestReclaimAndLostActive(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Lease("mac", "", []string{"acme"}, -time.Second, time.Hour, nil, Yield{}); err != nil || got == nil || got.ID != r.ID {
		t.Fatalf("lease = %+v %v", got, err)
	}
	if n, _ := s.RequeueExpired(); n != 1 {
		t.Fatalf("requeued %d", n)
	}
	if lost, _ := s.LostActive("mac", []string{r.ID}); len(lost) != 1 {
		t.Fatalf("queued run should not count as owned before reclaim: %v", lost)
	}
	if err := s.ReclaimActive("mac", []string{r.ID}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(r.ID); got.Status != "running" || got.WorkerID != "mac" {
		t.Fatalf("after reclaim: %s %s", got.Status, got.WorkerID)
	}
	if lost, _ := s.LostActive("mac", []string{r.ID}); len(lost) != 0 {
		t.Fatalf("lost = %v", lost)
	}
	if lost, _ := s.LostActive("other", []string{r.ID}); len(lost) != 1 {
		t.Fatalf("other worker should be told to stop: %v", lost)
	}
	if got, _ := s.Lease("mac", "", []string{"acme"}, time.Minute, time.Hour, nil, Yield{}); got != nil {
		t.Fatalf("reclaimed run leased again: %+v", got)
	}
}

func TestReclaimKeepsWaitingState(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	waitingRun := func(waiting, msg string) *protocol.Run {
		t.Helper()
		r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: "queued"})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.Lease("mac", "", []string{"acme"}, -time.Second, time.Hour, nil, Yield{}); err != nil || got == nil || got.ID != r.ID {
			t.Fatalf("lease = %+v %v", got, err)
		}
		if err := s.UpdateRun(r.ID, "mac", protocol.RunUpdate{Status: "running", CurrentStep: "approve", WaitingFor: waiting,
			Message: msg, State: []byte(`{"visits":{"approve":1}}`)}); err != nil {
			t.Fatal(err)
		}
		if n, err := s.RequeueExpired(); err != nil || n != 1 {
			t.Fatalf("requeued %d %v", n, err)
		}
		return r
	}
	finish := func(id string) {
		t.Helper()
		if err := s.SetStatus(id, anyStatus, "cancelled", "done"); err != nil {
			t.Fatal(err)
		}
	}

	r := waitingRun("approval", "Approve deploy?")
	if got, _ := s.GetRun(r.ID); got.Status != "queued" || got.WaitingFor != "approval" || got.WorkerID != "mac" || got.Message != "Approve deploy?" {
		t.Fatalf("after requeue: %s %q %s %q", got.Status, got.WaitingFor, got.WorkerID, got.Message)
	}
	if err := s.ReclaimActive("mac", []string{r.ID}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(r.ID); got.Status != "running" || got.WaitingFor != "approval" || got.Message != "Approve deploy?" {
		t.Fatalf("after reclaim: %s %q %q", got.Status, got.WaitingFor, got.Message)
	}
	finish(r.ID)

	r = waitingRun("", "working")
	if got, _ := s.GetRun(r.ID); got.Message != "worker lease expired; requeued" {
		t.Fatalf("requeue message = %q", got.Message)
	}
	if err := s.ReclaimActive("mac", []string{r.ID}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(r.ID); got.Status != "running" || got.Message != "" || got.WaitingFor != "" {
		t.Fatalf("after reclaim: %s %q %q", got.Status, got.Message, got.WaitingFor)
	}
	finish(r.ID)

	for _, w := range []string{"mac", "other"} {
		r = waitingRun("approval", "Approve deploy?")
		got, err := s.Lease(w, "", []string{"acme"}, time.Minute, 0, nil, Yield{})
		if err != nil || got == nil || got.ID != r.ID {
			t.Fatalf("%s lease = %+v %v", w, got, err)
		}
		if got.WaitingFor != "" || got.WorkerID != w {
			t.Fatalf("%s lease kept waiting state: %q %s", w, got.WaitingFor, got.WorkerID)
		}
		finish(r.ID)
	}
}

func TestReclaimedWaitingRunSkipsConcurrency(t *testing.T) {
	for _, waiting := range []string{"checks", "approval"} {
		t.Run(waiting, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			max := map[string]int{"acme": 1}
			r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: "queued"})
			if err != nil {
				t.Fatal(err)
			}
			if got, err := s.Lease("mac", "", []string{"acme"}, -time.Second, time.Hour, max, Yield{}); err != nil || got == nil || got.ID != r.ID {
				t.Fatalf("lease = %+v %v", got, err)
			}
			if err := s.UpdateRun(r.ID, "mac", protocol.RunUpdate{Status: "running", WaitingFor: waiting}); err != nil {
				t.Fatal(err)
			}
			if n, _ := s.RequeueExpired(); n != 1 {
				t.Fatalf("requeued %d", n)
			}
			if err := s.ReclaimActive("mac", []string{r.ID}, time.Minute); err != nil {
				t.Fatal(err)
			}
			r2, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-2", Title: "t"}, Status: "queued"})
			if err != nil {
				t.Fatal(err)
			}
			if got, err := s.Lease("mac", "", []string{"acme"}, time.Minute, time.Hour, max, Yield{}); err != nil || got == nil || got.ID != r2.ID {
				t.Fatalf("second run blocked by reclaimed waiting run: %+v %v", got, err)
			}
		})
	}
}

func TestUpdateRunRejectsInvalidStatus(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Lease("mac", "", []string{"acme"}, time.Minute, time.Hour, nil, Yield{}); err != nil || got == nil || got.ID != r.ID {
		t.Fatalf("lease = %+v %v", got, err)
	}
	for _, st := range []string{"", "queued", "pending", "bogus"} {
		if err := s.UpdateRun(r.ID, "mac", protocol.RunUpdate{Status: st, CurrentStep: "evil"}); err == nil {
			t.Fatalf("status %q accepted", st)
		}
		if got, _ := s.GetRun(r.ID); got.Status != "running" || got.WorkerID != "mac" || got.CurrentStep != "" {
			t.Fatalf("status %q changed run: %+v", st, got)
		}
	}
	if err := s.UpdateRun(r.ID, "mac", protocol.RunUpdate{Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(r.ID); got.Status != "failed" {
		t.Fatalf("status = %s", got.Status)
	}
}

func TestRetryRun(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusFailed})
	if err != nil {
		t.Fatal(err)
	}
	seed := func(runID string) {
		t.Helper()
		for _, k := range []string{"gate#1", "ask#1"} {
			if ok, err := s.Decide(protocol.Decision{RunID: runID, Key: k, Approved: k == "ask#1", Comment: "old"}); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
		if err := s.Cancel(runID); err != nil {
			t.Fatal(err)
		}
	}
	seed(r.ID)

	other, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusQueued})
	if err != nil || other == nil {
		t.Fatalf("create other: %v", err)
	}
	if _, err := s.RetryRun(r.ID, "@start"); !errors.Is(err, ErrActiveRun) {
		t.Fatalf("retry with another active run: err = %v, want ErrActiveRun", err)
	}
	if c, _ := s.Control(r.ID); len(c.Decisions) != 2 || !c.Cancelled {
		t.Fatalf("conflicting retry changed control: %+v", c)
	}
	if err := s.SetStatus(other.ID, anyStatus, model.StatusCancelled, "x"); err != nil {
		t.Fatal(err)
	}

	n, err := s.RetryRun(r.ID, "@start")
	if err != nil || n != 2 {
		t.Fatalf("retry = %d %v", n, err)
	}
	if c, err := s.Control(r.ID); err != nil || len(c.Decisions) != 0 || c.Cancelled {
		t.Fatalf("control after retry = %+v %v", c, err)
	}
	if got, _ := s.GetRun(r.ID); got.Status != model.StatusQueued || got.StartStep != "@start" || got.Message != "retry" {
		t.Fatalf("run after retry: status=%s start=%s msg=%s", got.Status, got.StartStep, got.Message)
	}

	if _, err := s.RetryRun("run_missing", "@start"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing run err = %v", err)
	}
	seed(other.ID)
	s.RetryRun("run_missing", "@start")
	if c, _ := s.Control(other.ID); len(c.Decisions) != 2 {
		t.Fatalf("other run decisions = %+v", c)
	}
}

func TestDecideOnce(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "A-1", Title: "t"}, Status: model.StatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Decide(protocol.Decision{RunID: r.ID, Key: "gate#1", Approved: true, Comment: "first"}); err != nil || !ok {
		t.Fatalf("first decide = %v %v", ok, err)
	}
	if ok, err := s.Decide(protocol.Decision{RunID: r.ID, Key: "gate#1", Approved: false, Comment: "second"}); err != nil || ok {
		t.Fatalf("second decide = %v %v", ok, err)
	}
	if ok, err := s.Decide(protocol.Decision{RunID: r.ID, Key: "gate#2", Approved: false}); err != nil || !ok {
		t.Fatalf("other key decide = %v %v", ok, err)
	}
	c, err := s.Control(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d := c.Decisions["gate#1"]; !d.Approved || d.Comment != "first" || len(c.Decisions) != 2 {
		t.Fatalf("decisions = %+v", c.Decisions)
	}
}

func TestCreateRunIfUnseen(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	seen := func(key string) int {
		return count(`SELECT COUNT(*) FROM seen_tasks WHERE project='p' AND task_key=?`, key)
	}
	runs := func(key string) int {
		return count(`SELECT COUNT(*) FROM runs WHERE project='p' AND task_key=?`, key)
	}

	if _, err := s.db.Exec(`CREATE TRIGGER fail_runs BEFORE INSERT ON runs BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRunIfUnseen(NewRun{Project: "p", Task: model.Task{Key: "K1", Title: "t", URL: "u"}, Status: model.StatusPending})
	if err == nil || run != nil {
		t.Fatalf("injected failure: run=%v err=%v", run, err)
	}
	if seen("K1") != 0 || runs("K1") != 0 {
		t.Fatalf("failure left seen=%d runs=%d", seen("K1"), runs("K1"))
	}
	if _, err := s.db.Exec(`DROP TRIGGER fail_runs`); err != nil {
		t.Fatal(err)
	}

	run, err = s.CreateRunIfUnseen(NewRun{Project: "p", Task: model.Task{Key: "K1", Title: "t", URL: "u"}, Status: model.StatusPending})
	if err != nil || run == nil || run.TaskKey != "K1" {
		t.Fatalf("retry: run=%+v err=%v", run, err)
	}
	if seen("K1") != 1 || runs("K1") != 1 {
		t.Fatalf("retry left seen=%d runs=%d", seen("K1"), runs("K1"))
	}

	run, err = s.CreateRunIfUnseen(NewRun{Project: "p", Task: model.Task{Key: "K1", Title: "t", URL: "u"}, Status: model.StatusPending})
	if err != nil || run != nil {
		t.Fatalf("already seen: run=%v err=%v", run, err)
	}
	if runs("K1") != 1 {
		t.Fatalf("already seen created a run: %d", runs("K1"))
	}

	if r, err := s.CreateRun(NewRun{Project: "p", Task: model.Task{Key: "K2", Title: "t", URL: "u"}, Status: model.StatusPending}); err != nil || r == nil {
		t.Fatalf("CreateRun: %v %v", r, err)
	}
	if seen("K2") != 1 {
		t.Fatal("CreateRun did not mark the task seen")
	}
	if _, err := s.db.Exec(`DELETE FROM seen_tasks WHERE task_key='K2'`); err != nil {
		t.Fatal(err)
	}
	run, err = s.CreateRunIfUnseen(NewRun{Project: "p", Task: model.Task{Key: "K2", Title: "t", URL: "u"}, Status: model.StatusPending})
	if err != nil || run != nil {
		t.Fatalf("active run conflict: run=%v err=%v", run, err)
	}
	if seen("K2") != 1 || runs("K2") != 1 {
		t.Fatalf("conflict left seen=%d runs=%d", seen("K2"), runs("K2"))
	}
}

func TestBadJSONColumnIsAnError(t *testing.T) {
	s := openTest(t)
	in, err := s.CreateIngest(NewIngest{Project: "p", Title: "t", Briefing: "b", Labels: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE ingests SET labels='[' WHERE id=?`, in.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetIngest(in.ID); err == nil {
		t.Fatal("malformed labels read without an error")
	}
}

func TestIngestRunFailedRetry(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	in, err := s.CreateIngest(NewIngest{Project: "p", Title: "t", Briefing: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkIngestRunFailed(in.ID, model.Task{Key: "K-1"}, "boom"); !errors.Is(err, ErrNotRetryable) {
		t.Fatalf("mark pending: %v", err)
	}
	if _, _, err := s.BeginIngestRunRetry(in.ID); !errors.Is(err, ErrNotRetryable) {
		t.Fatalf("begin pending: %v", err)
	}
	claimed, err := s.ClaimIngests("w", []string{"p"})
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || !regexp.MustCompile(`^IN-[0-9A-F]{6}$`).MatchString(claimed[0].InternalKey) {
		t.Fatalf("claimed = %+v, want an IN-XXXXXX internal key", claimed)
	}
	if err := s.FinishIngest(in.ID, "w", "K-1", "u", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkIngestRunFailed(in.ID, model.Task{Key: "K-1"}, "boom"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetIngest(in.ID); got.Status != "run_failed" || got.Error != "boom" || got.TaskKey != "K-1" || got.RunID != "" {
		t.Fatalf("ingest = %+v", got)
	}
	if err := s.RetryIngest(in.ID); !errors.Is(err, ErrNotRetryable) {
		t.Fatalf("retry run_failed: %v", err)
	}
	got, task, err := s.BeginIngestRunRetry(in.ID)
	if err != nil || got.Status != "done" || got.Error != "" || task.Key != "K-1" {
		t.Fatalf("begin = %+v %+v %v", got, task, err)
	}
	if _, _, err := s.BeginIngestRunRetry(in.ID); !errors.Is(err, ErrNotRetryable) {
		t.Fatalf("second begin: %v", err)
	}
	if err := s.SetIngestRun(in.ID, "r1"); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkIngestRunFailed(in.ID, model.Task{}, "late"); !errors.Is(err, ErrNotRetryable) {
		t.Fatalf("mark with run: %v", err)
	}
}

func TestRenewIngests(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a, _ := s.CreateIngest(NewIngest{Project: "p", Title: "a", Briefing: "b"})
	b, _ := s.CreateIngest(NewIngest{Project: "p", Title: "b", Briefing: "b"})
	if _, err := s.ClaimIngests("w1", []string{"p"}); err != nil {
		t.Fatal(err)
	}
	c, _ := s.CreateIngest(NewIngest{Project: "p", Title: "c", Briefing: "b"})
	if _, err := s.ClaimIngests("w2", []string{"p"}); err != nil {
		t.Fatal(err)
	}
	d, _ := s.CreateIngest(NewIngest{Project: "p", Title: "d", Briefing: "b"})
	if _, err := s.ClaimIngests("w1", []string{"p"}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishIngest(d.ID, "w1", "K", "u", ""); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-10 * time.Minute).UnixMilli()
	if _, err := s.db.Exec(`UPDATE ingests SET updated_at=?`, stale); err != nil {
		t.Fatal(err)
	}
	if err := s.RenewIngests("w1", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RenewIngests("w1", []string{a.ID, c.ID, d.ID}); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		id    string
		fresh bool
	}{{a.ID, true}, {b.ID, false}, {c.ID, false}, {d.ID, false}} {
		got, _ := s.GetIngest(x.id)
		if fresh := got.UpdatedAt.UnixMilli() > stale; fresh != x.fresh {
			t.Errorf("ingest %s fresh = %v, want %v", got.Title, fresh, x.fresh)
		}
	}
	got, err := s.ClaimIngests("w3", []string{"p"})
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, in := range got {
		titles = append(titles, in.Title)
	}
	sort.Strings(titles)
	if strings.Join(titles, ",") != "b,c" {
		t.Fatalf("w3 claimed %v, want [b c]", titles)
	}
	if in, _ := s.GetIngest(a.ID); in.WorkerID != "w1" || in.Status != "processing" {
		t.Fatalf("renewed ingest = %+v", in)
	}
}

func TestSetRepoOnlyPendingQueued(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, st := range []string{model.StatusPending, model.StatusQueued, model.StatusRunning,
		model.StatusSucceeded, model.StatusFailed, model.StatusCancelled} {
		r, err := s.CreateRun(NewRun{Project: "acme", Task: model.Task{Key: "R-" + st, Title: "t"}, Repo: "old", Status: model.StatusPending})
		if err != nil {
			t.Fatal(err)
		}
		if st != model.StatusPending {
			if _, err := s.db.Exec(`UPDATE runs SET status=? WHERE id=?`, st, r.ID); err != nil {
				t.Fatal(err)
			}
		}
		err = s.SetRepo(r.ID, "new")
		want := "old"
		if st == model.StatusPending || st == model.StatusQueued {
			if err != nil {
				t.Fatalf("%s: %v", st, err)
			}
			want = "new"
		} else if !errors.Is(err, ErrRepoLocked) {
			t.Fatalf("%s: err = %v, want ErrRepoLocked", st, err)
		}
		if got, err := s.GetRun(r.ID); err != nil || got.Repo != want {
			t.Fatalf("%s: repo = %+v %v, want %q", st, got, err, want)
		}
	}
	if err := s.SetRepo("run_missing", "new"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: err = %v", err)
	}
}

func TestRetryIngest(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.RetryIngest("does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown id err = %v", err)
	}
	notRetryable := func(id, wantStatus string) {
		t.Helper()
		before, err := s.GetIngest(id)
		if err != nil {
			t.Fatal(err)
		}
		if before.Status != wantStatus {
			t.Fatalf("status = %q, want %q", before.Status, wantStatus)
		}
		if err := s.RetryIngest(id); !errors.Is(err, ErrNotRetryable) {
			t.Fatalf("retry %s err = %v", wantStatus, err)
		}
		after, err := s.GetIngest(id)
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != before.Status || after.WorkerID != before.WorkerID || after.Error != before.Error || !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("row changed: before %+v after %+v", before, after)
		}
	}

	a, err := s.CreateIngest(NewIngest{Project: "acme", Title: "a", Briefing: "brief"})
	if err != nil {
		t.Fatal(err)
	}
	notRetryable(a.ID, "pending")
	if list, err := s.ClaimIngests("w", []string{"acme"}); err != nil || len(list) != 1 {
		t.Fatalf("claim = %v %v", list, err)
	}
	notRetryable(a.ID, "processing")
	if got, _ := s.GetIngest(a.ID); got.WorkerID != "w" {
		t.Fatalf("worker_id = %q", got.WorkerID)
	}
	if err := s.FailIngest(a.ID, "w", "boom"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetIngest(a.ID); got.Status != "failed" || got.WorkerID != "w" || got.Error != "boom" {
		t.Fatalf("failed ingest = %+v", got)
	}
	if err := s.RetryIngest(a.ID); err != nil {
		t.Fatalf("retry failed err = %v", err)
	}
	if got, _ := s.GetIngest(a.ID); got.Status != "pending" || got.WorkerID != "" || got.Error != "" {
		t.Fatalf("retried ingest = %+v", got)
	}

	b, err := s.CreateIngest(NewIngest{Project: "beta", Title: "b", Briefing: "brief"})
	if err != nil {
		t.Fatal(err)
	}
	if list, err := s.ClaimIngests("w2", []string{"beta"}); err != nil || len(list) != 1 {
		t.Fatalf("claim b = %v %v", list, err)
	}
	if err := s.FinishIngest(b.ID, "w2", "T-1", "http://t/1", ""); err != nil {
		t.Fatal(err)
	}
	notRetryable(b.ID, "done")
}

func TestInboxIngestTitleAuto(t *testing.T) {
	s := openTemp(t)
	auto, err := s.CreateIngest(NewIngest{Project: "p", Title: "first line", Briefing: "first line\nmore", TitleAuto: true})
	if err != nil || !auto.TitleAuto || auto.Source != "inbox" || auto.Title != "first line" {
		t.Fatalf("auto = %+v %v", auto, err)
	}
	typed, err := s.CreateIngest(NewIngest{Project: "p", Title: "Typed", Briefing: "b"})
	if err != nil || typed.TitleAuto {
		t.Fatalf("typed = %+v %v", typed, err)
	}
	if _, err := s.ClaimIngests("w1", []string{"p"}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishIngest(auto.ID, "w1", "T-1", "", "Generated"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishIngest(typed.ID, "w1", "T-2", "", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetIngest(typed.ID); got.Title != "Typed" || got.Status != "done" {
		t.Fatalf("typed after finish = %+v", got)
	}
	if got, _ := s.GetIngest(auto.ID); got.Title != "Generated" || !got.TitleAuto || got.Status != "done" {
		t.Fatalf("after set = %+v", got)
	}
	calls := []protocol.UsageRecord{{ID: "u1", Step: "ingest_title", Provider: "claude-code", Model: "haiku", CostUSD: 0.01, Measured: true, At: time.Now()}}
	for range 2 {
		if err := s.AddCalls("", "p", "w1", calls); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.UsageRows(time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil || len(rows) != 1 || rows[0].RunID != "" || rows[0].CycleID != "" || rows[0].Step != "ingest_title" || rows[0].Project != "p" {
		t.Fatalf("rows = %+v %v", rows, err)
	}
}
