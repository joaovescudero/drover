package queue

import (
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/model"
)

func child(key string, blockedBy ...string) model.Child {
	c := model.Child{Task: model.Task{Key: key, Title: "T" + key}}
	for _, b := range blockedBy {
		c.BlockedBy = append(c.BlockedBy, model.Blocker{Key: b})
	}
	return c
}

func states(items []*Item) string {
	var b strings.Builder
	for i, it := range items {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(it.Key + "=" + it.State)
	}
	return b.String()
}

func mustReconcile(t *testing.T, q *Queue, items []*Item, f Facts) []*Item {
	t.Helper()
	items, _, err := Reconcile(q, items, f)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

// chain is A1 → A2 → A3 plus B independent, like a phase split into a
// sequence and a free item.
func chain() []model.Child {
	return []model.Child{child("1"), child("2", "1"), child("3", "2"), child("9")}
}

func TestProposedQueueReadsPlanButStartsNothing(t *testing.T) {
	q := &Queue{ID: "q", ParentKey: "100", State: Proposed}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: chain()})
	if got := states(items); got != "1=ready 2=waiting 3=waiting 9=ready" {
		t.Fatalf("states = %s", got)
	}
	if q.State != Proposed {
		t.Fatalf("queue = %s", q.State)
	}
	if s := Startable(q, items); len(s) != 0 {
		t.Fatalf("proposed queue must not start items, got %d", len(s))
	}
}

func TestApproveRequiresItemsAndNoCycle(t *testing.T) {
	q := &Queue{ID: "q", State: Proposed}
	if _, err := Act(q, nil, ActionApprove, "", ""); err == nil {
		t.Fatal("approve with no items must fail")
	}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: []model.Child{child("1", "2"), child("2", "1")}})
	if !strings.Contains(q.Problem, "cycle") {
		t.Fatalf("problem = %q", q.Problem)
	}
	if _, err := Act(q, items, ActionApprove, "", ""); err == nil {
		t.Fatal("approve with a cycle must fail")
	}
}

// The gate is the merge: an item starts only after its blocker is done, never
// while the blocker's run is still running (parked on CI or review).
func TestSequenceAdvancesOnlyWhenBlockerDone(t *testing.T) {
	q := &Queue{ID: "q", ParentKey: "100", State: Proposed}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: chain()})
	if _, err := Act(q, items, ActionApprove, "", ""); err != nil {
		t.Fatal(err)
	}
	items = mustReconcile(t, q, items, Facts{})
	start := Startable(q, items)
	if len(start) != 2 || start[0].Key != "1" || start[1].Key != "9" {
		t.Fatalf("startable = %v", start)
	}
	for _, it := range start {
		if _, err := Started(q, it, "r"+it.Key, "run created"); err != nil {
			t.Fatal(err)
		}
	}
	runs := map[string]Run{"1": {ID: "r1", Status: "running"}, "9": {ID: "r9", Status: "running"}}
	items = mustReconcile(t, q, items, Facts{Runs: runs})
	if got := states(items); got != "1=running 2=waiting 3=waiting 9=running" {
		t.Fatalf("states = %s", got)
	}
	runs["1"] = Run{ID: "r1", Status: "succeeded"}
	items = mustReconcile(t, q, items, Facts{Runs: runs})
	if got := states(items); got != "1=done 2=ready 3=waiting 9=running" {
		t.Fatalf("states = %s", got)
	}
	if s := Startable(q, items); len(s) != 1 || s[0].Key != "2" {
		t.Fatalf("startable = %v", s)
	}
}

func TestFailureStallsAndSkipFreesDependents(t *testing.T) {
	q := &Queue{ID: "q", State: Active}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: []model.Child{child("1"), child("2", "1")},
		Runs: map[string]Run{"1": {ID: "r1", Status: "failed"}}})
	if got := states(items); got != "1=failed 2=waiting" {
		t.Fatalf("states = %s", got)
	}
	if q.State != Stalled {
		t.Fatalf("queue = %s, want stalled", q.State)
	}
	// Closing the failed run does not free its dependents (the run stays failed).
	items = mustReconcile(t, q, items, Facts{Runs: map[string]Run{"1": {ID: "r1", Status: "failed"}}})
	if items[1].State != ItemWaiting {
		t.Fatalf("dependent freed without skip: %s", states(items))
	}
	if _, err := Act(q, items, ActionSkip, "1", ""); err != nil {
		t.Fatal(err)
	}
	items = mustReconcile(t, q, items, Facts{Runs: map[string]Run{"1": {ID: "r1", Status: "failed"}}})
	if got := states(items); got != "1=skipped 2=ready" || q.State != Active {
		t.Fatalf("states = %s queue = %s", got, q.State)
	}
}

func TestRetryMovesFailedItemBackToRunning(t *testing.T) {
	q := &Queue{ID: "q", State: Active}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: []model.Child{child("1")},
		Runs: map[string]Run{"1": {ID: "r1", Status: "failed"}}})
	items = mustReconcile(t, q, items, Facts{Runs: map[string]Run{"1": {ID: "r1", Status: "queued"}}})
	if items[0].State != ItemRunning || q.State != Active {
		t.Fatalf("states = %s queue = %s", states(items), q.State)
	}
}

func TestHeldAndExternalBlockers(t *testing.T) {
	q := &Queue{ID: "q", State: Active}
	c := child("1")
	c.Task.Labels = []string{"Needs-Info"}
	ext := child("2")
	ext.BlockedBy = []model.Blocker{{Key: "other/repo#5", Closed: false}}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: []model.Child{c, ext}, HoldLabels: []string{"needs-info"}})
	if got := states(items); got != "1=held 2=waiting" || q.State != Stalled {
		t.Fatalf("states = %s queue = %s", got, q.State)
	}
	c.Task.Labels = nil
	ext.BlockedBy[0].Closed = true
	items = mustReconcile(t, q, items, Facts{Fresh: true, Children: []model.Child{c, ext}, HoldLabels: []string{"needs-info"}})
	if got := states(items); got != "1=ready 2=ready" || q.State != Active {
		t.Fatalf("states = %s queue = %s", got, q.State)
	}
}

func TestTrackerChangesOnlyAffectItemsNotStarted(t *testing.T) {
	q := &Queue{ID: "q", State: Active}
	runs := map[string]Run{"1": {ID: "r1", Status: "running"}}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: []model.Child{child("1"), child("2"), child("3")}, Runs: runs})
	// 1 is running; a new blocker on 1 and the unlinking of 1 and 2 must not
	// move it, while 2 (not started) leaves the queue and 3 gains a blocker.
	items = mustReconcile(t, q, items, Facts{Fresh: true, Children: []model.Child{child("3", "1")}, Runs: runs})
	if got := states(items); got != "1=running 3=waiting 2=removed" {
		t.Fatalf("states = %s", got)
	}
	// 2 is linked again: back to the queue.
	items = mustReconcile(t, q, items, Facts{Fresh: true, Children: []model.Child{child("1"), child("2"), child("3", "1")}, Runs: runs})
	if got := states(items); got != "1=running 2=ready 3=waiting" {
		t.Fatalf("states = %s", got)
	}
}

func TestClosedInTrackerCountsAsDoneAndFinishesQueue(t *testing.T) {
	q := &Queue{ID: "q", State: Active}
	a, b := child("1"), child("2", "1")
	a.Closed = true
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: []model.Child{a, b}})
	if got := states(items); got != "1=done 2=ready" {
		t.Fatalf("states = %s", got)
	}
	items = mustReconcile(t, q, items, Facts{Runs: map[string]Run{"2": {ID: "r2", Status: "succeeded"}}})
	if q.State != Done {
		t.Fatalf("queue = %s, want done (%s)", q.State, states(items))
	}
	// A terminal queue never changes again.
	_, ch, err := Reconcile(q, items, Facts{Fresh: true})
	if err != nil || len(ch) != 0 {
		t.Fatalf("terminal queue changed: %v %v", ch, err)
	}
}

func TestPausedQueueStartsNothingAndResumes(t *testing.T) {
	q := &Queue{ID: "q", State: Active}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: []model.Child{child("1")}})
	if _, err := Act(q, items, ActionPause, "", ""); err != nil {
		t.Fatal(err)
	}
	items = mustReconcile(t, q, items, Facts{})
	if len(Startable(q, items)) != 0 || q.State != Paused {
		t.Fatalf("paused queue: %s %s", q.State, states(items))
	}
	if _, err := Act(q, items, ActionResume, "", ""); err != nil {
		t.Fatal(err)
	}
	if len(Startable(q, items)) != 1 {
		t.Fatal("resumed queue must start the ready item")
	}
}

func TestIllegalActionsAreRefused(t *testing.T) {
	q := &Queue{ID: "q", State: Active}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: []model.Child{child("1")},
		Runs: map[string]Run{"1": {ID: "r1", Status: "running"}}})
	cases := []struct{ action, item string }{
		{ActionApprove, ""}, {ActionResume, ""}, {ActionSkip, "1"}, {ActionSkip, "nope"}, {"bogus", ""},
	}
	for _, c := range cases {
		if _, err := Act(q, items, c.action, c.item, ""); err == nil {
			t.Errorf("%s %s: want error", c.action, c.item)
		}
	}
	if _, err := Act(q, items, ActionCancel, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := Act(q, items, ActionPause, "", ""); err == nil {
		t.Fatal("cancelled queue accepted an action")
	}
}

func TestTransitionTableRejectsSkippingStates(t *testing.T) {
	if CanItem(ItemDone, ItemRunning) || CanItem(ItemRunning, ItemReady) || CanItem(ItemSkipped, ItemWaiting) {
		t.Fatal("terminal or started items must not go back")
	}
	if CanQueue(Done, Active) || CanQueue(Cancelled, Active) || CanQueue(Proposed, Paused) {
		t.Fatal("queue table too permissive")
	}
}

func TestCycleHelper(t *testing.T) {
	if c := Cycle(chain()); c != nil {
		t.Fatalf("chain has no cycle, got %v", c)
	}
	c := Cycle([]model.Child{child("1", "3"), child("2", "1"), child("3", "2")})
	if len(c) != 4 || c[0] != c[3] {
		t.Fatalf("cycle = %v", c)
	}
}
