package store

import (
	"errors"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/queue"
)

func kid(key string, blockedBy ...string) model.Child {
	c := model.Child{Task: model.Task{Key: key, Title: "Task " + key, URL: "https://x/" + key}}
	for _, b := range blockedBy {
		c.BlockedBy = append(c.BlockedBy, model.Blocker{Key: b})
	}
	return c
}

func itemStates(t *testing.T, s *Store, id string) map[string]string {
	t.Helper()
	q, err := s.GetQueue(id)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{"queue": q.State}
	for _, it := range q.Items {
		out[it.Key] = it.State
	}
	return out
}

func finishRun(t *testing.T, s *Store, runID, status string) {
	t.Helper()
	if err := s.SetStatus(runID, anyStatus, status, "test"); err != nil {
		t.Fatal(err)
	}
}

func TestQueueLifecycle(t *testing.T) {
	s := openTest(t)
	cfg := QueueConfig{HoldLabels: []string{"needs-info"}, Route: func(model.Task) string { return "mono" }}
	q, created, err := s.CreateQueue("initech", "100", "", "", "", "adopted")
	if err != nil || !created || q.State != queue.Proposed {
		t.Fatalf("create = %+v %v %v", q, created, err)
	}
	if _, again, _ := s.CreateQueue("initech", "100", "", "", "run-x", "proposed"); again {
		t.Fatal("second open queue for the same parent")
	}
	if err := s.ActQueue(q.ID, queue.ActionApprove, "", "", cfg); !errors.Is(err, ErrQueueAction) {
		t.Fatalf("approve before the tracker read: %v", err)
	}
	held := kid("4")
	held.Task.Labels = []string{"needs-info"}
	snap := protocol.QueueSnapshot{Parent: model.Task{Key: "100", Title: "Parent"},
		Children: []model.Child{kid("1"), kid("2", "1"), kid("3"), held}}
	if err := s.SyncQueue(q.ID, snap, cfg); err != nil {
		t.Fatal(err)
	}
	if got := itemStates(t, s, q.ID); got["1"] != "ready" || got["2"] != "waiting" || got["4"] != "held" || got["queue"] != "proposed" {
		t.Fatalf("after read: %v", got)
	}
	if runs, _ := s.ListRuns("initech", "", "", 0); len(runs) != 0 {
		t.Fatalf("proposed queue created runs: %d", len(runs))
	}
	keys, _ := s.QueuedTaskKeys("initech")
	if !keys["100"] || !keys["2"] {
		t.Fatalf("queued keys = %v", keys)
	}

	if err := s.ActQueue(q.ID, queue.ActionApprove, "", "ok", cfg); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetQueue(q.ID)
	runOf := map[string]string{}
	for _, it := range got.Items {
		runOf[it.Key] = it.RunID
	}
	if got.State != queue.Active || runOf["1"] == "" || runOf["3"] == "" || runOf["2"] != "" {
		t.Fatalf("after approve: %+v", got.Items)
	}
	r1, _ := s.GetRun(runOf["1"])
	if r1.Status != model.StatusQueued || r1.Repo != "mono" || r1.TaskTitle != "Task 1" {
		t.Fatalf("run 1 = %+v", r1)
	}
	if refs, _ := s.QueueRefs([]string{r1.ID}); refs[r1.ID] == nil || refs[r1.ID].Position != 1 || refs[r1.ID].Total != 4 {
		t.Fatalf("refs = %+v", refs[r1.ID])
	}

	finishRun(t, s, runOf["1"], model.StatusSucceeded)
	finishRun(t, s, runOf["3"], model.StatusFailed)
	if err := s.AdvanceQueue(q.ID, cfg); err != nil {
		t.Fatal(err)
	}
	st := itemStates(t, s, q.ID)
	if st["1"] != "done" || st["2"] != "running" || st["3"] != "failed" || st["queue"] != "active" {
		t.Fatalf("after merge: %v", st)
	}
	got, _ = s.GetQueue(q.ID)
	for _, it := range got.Items {
		runOf[it.Key] = it.RunID
	}
	finishRun(t, s, runOf["2"], model.StatusSucceeded)
	if err := s.AdvanceQueue(q.ID, cfg); err != nil {
		t.Fatal(err)
	}
	if st := itemStates(t, s, q.ID); st["queue"] != "stalled" {
		t.Fatalf("failed + held must stall: %v", st)
	}
	if _, err := s.RetryRun(runOf["3"], ""); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceQueue(q.ID, cfg); err != nil {
		t.Fatal(err)
	}
	if st := itemStates(t, s, q.ID); st["3"] != "running" || st["queue"] != "active" {
		t.Fatalf("after retry: %v", st)
	}
	finishRun(t, s, runOf["3"], model.StatusSucceeded)
	if err := s.ActQueue(q.ID, queue.ActionSkip, "4", "not needed", cfg); err != nil {
		t.Fatal(err)
	}
	final, _ := s.GetQueue(q.ID)
	if final.State != queue.Done {
		t.Fatalf("queue = %s", final.State)
	}
	if len(final.Events) < 10 || final.Events[0].To != queue.Done {
		t.Fatalf("history = %+v", final.Events)
	}
	if err := s.ActQueue(q.ID, queue.ActionPause, "", "", cfg); !errors.Is(err, ErrQueueAction) {
		t.Fatalf("action on a done queue: %v", err)
	}
	if keys, _ := s.QueuedTaskKeys("initech"); len(keys) != 0 {
		t.Fatalf("done queue still owns keys: %v", keys)
	}
}

func TestQueueAdoptLinksActiveRun(t *testing.T) {
	s := openTest(t)
	cfg := QueueConfig{}
	existing, err := s.CreateRun(NewRun{Project: "initech", Task: model.Task{Key: "2", Title: "Task 2"}, Status: model.StatusRunning})
	if err != nil {
		t.Fatal(err)
	}
	q, _, _ := s.CreateQueue("initech", "100", "", "", "", "adopted")
	snap := protocol.QueueSnapshot{Children: []model.Child{kid("1"), kid("2", "1"), kid("3", "2")}}
	if err := s.SyncQueue(q.ID, snap, cfg); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetQueue(q.ID)
	if got.Items[1].State != queue.ItemRunning || got.Items[1].RunID != existing.ID || got.Items[1].RunStatus != "running" {
		t.Fatalf("item 2 = %+v", got.Items[1])
	}
	time.Sleep(time.Millisecond)
	if err := s.ActQueue(q.ID, queue.ActionApprove, "", "", cfg); err != nil {
		t.Fatal(err)
	}
	runs, _ := s.ListRuns("initech", "", "", 0)
	if len(runs) != 2 {
		t.Fatalf("runs = %d", len(runs))
	}
}

func TestQueueRunningItemWithMissingRunFails(t *testing.T) {
	s := openTest(t)
	cfg := QueueConfig{}
	q, _, _ := s.CreateQueue("initech", "100", "", "", "", "adopted")
	snap := protocol.QueueSnapshot{Children: []model.Child{kid("1"), kid("2", "1")}}
	if err := s.SyncQueue(q.ID, snap, cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.ActQueue(q.ID, queue.ActionApprove, "", "", cfg); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetQueue(q.ID)
	runID := got.Items[0].RunID
	if got.Items[0].State != queue.ItemRunning || runID == "" {
		t.Fatalf("item 1 = %+v", got.Items[0])
	}
	if _, err := s.db.Exec(`DELETE FROM runs WHERE id=?`, runID); err != nil {
		t.Fatal(err)
	}
	if err := s.AdvanceQueue(q.ID, cfg); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetQueue(q.ID)
	if got.State != queue.Stalled || got.Items[0].State != queue.ItemFailed || got.Items[0].RunID != runID {
		t.Fatalf("queue = %s item 1 = %+v", got.State, got.Items[0])
	}
	var found bool
	for _, e := range got.Events {
		if e.Item == "1" && e.From == queue.ItemRunning && e.To == queue.ItemFailed && e.Reason == "linked run "+runID+" missing" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no failed event for item 1: %+v", got.Events)
	}
	events := len(got.Events)
	if err := s.AdvanceQueue(q.ID, cfg); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.GetQueue(q.ID); len(got.Events) != events {
		t.Fatalf("repeat advance added events: %+v", got.Events[:len(got.Events)-events])
	}
	if err := s.ActQueue(q.ID, queue.ActionSkip, "1", "run lost", cfg); err != nil {
		t.Fatal(err)
	}
	if st := itemStates(t, s, q.ID); st["1"] != "skipped" || st["2"] != "running" || st["queue"] != "active" {
		t.Fatalf("after skip: %v", st)
	}
}
