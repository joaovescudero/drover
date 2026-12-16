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

func itemChanges(changes []Change) []Change {
	var out []Change
	for _, c := range changes {
		if c.Item != "" {
			out = append(out, c)
		}
	}
	return out
}

func TestRunningItemWithoutRunFailsAndStalls(t *testing.T) {
	q := &Queue{ID: "q", State: Active}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: []model.Child{child("1"), child("2", "1")},
		Runs: map[string]Run{"1": {ID: "r1", Status: "running"}}})
	if got := states(items); got != "1=running 2=waiting" || q.State != Active {
		t.Fatalf("states = %s queue = %s", got, q.State)
	}
	items, changes, err := Reconcile(q, items, Facts{})
	if err != nil {
		t.Fatal(err)
	}
	if got := states(items); got != "1=failed 2=waiting" || q.State != Stalled {
		t.Fatalf("states = %s queue = %s", got, q.State)
	}
	ic := itemChanges(changes)
	want := Change{Item: "1", From: ItemRunning, To: ItemFailed, Reason: "linked run r1 missing"}
	if len(ic) != 1 || ic[0] != want {
		t.Fatalf("item changes = %+v", ic)
	}
	if items[0].RunID != "r1" {
		t.Fatalf("run id = %q, want r1 kept", items[0].RunID)
	}
	var stall string
	for _, c := range changes {
		if c.Item == "" && c.To == Stalled {
			stall = c.Reason
		}
	}
	if !strings.Contains(stall, "failed: 1") {
		t.Fatalf("stall reason = %q", stall)
	}
	items, changes, err = Reconcile(q, items, Facts{})
	if err != nil {
		t.Fatal(err)
	}
	if ic := itemChanges(changes); len(ic) != 0 || items[0].State != ItemFailed {
		t.Fatalf("repeat reconcile changes = %+v states = %s", ic, states(items))
	}
	if _, err := Act(q, items, ActionSkip, "1", ""); err != nil {
		t.Fatal(err)
	}
	items = mustReconcile(t, q, items, Facts{})
	if got := states(items); got != "1=skipped 2=ready" || q.State != Active {
		t.Fatalf("states = %s queue = %s", got, q.State)
	}
}

func TestRunningItemWithoutRunRetries(t *testing.T) {
	q := &Queue{ID: "q", State: Active}
	items := mustReconcile(t, q, nil, Facts{Fresh: true, Children: []model.Child{child("1")},
		Runs: map[string]Run{"1": {ID: "r1", Status: "running"}}})
	items = mustReconcile(t, q, items, Facts{})
	if items[0].State != ItemFailed || q.State != Stalled {
		t.Fatalf("states = %s queue = %s", states(items), q.State)
	}
	items = mustReconcile(t, q, items, Facts{Runs: map[string]Run{"1": {ID: "r2", Status: "queued"}}})
	if items[0].State != ItemRunning || items[0].RunID != "r2" || q.State != Active {
		t.Fatalf("states = %s run = %s queue = %s", states(items), items[0].RunID, q.State)
	}
}

func TestRunningItemWithoutRunIDFails(t *testing.T) {
	q := &Queue{ID: "q", State: Active}
	items := []*Item{{Key: "1", State: ItemRunning}}
	items, changes, err := Reconcile(q, items, Facts{})
	if err != nil {
		t.Fatal(err)
	}
	ic := itemChanges(changes)
	want := Change{Item: "1", From: ItemRunning, To: ItemFailed, Reason: "no linked run"}
	if len(ic) != 1 || ic[0] != want || items[0].State != ItemFailed {
		t.Fatalf("item changes = %+v states = %s", ic, states(items))
	}
}

func TestRunningItemWithExistingRunIsUnchanged(t *testing.T) {
	for _, status := range []string{"pending", "queued", "running"} {
		q := &Queue{ID: "q", State: Active}
		items := []*Item{{Key: "1", State: ItemRunning, RunID: "r1"}}
		items, changes, err := Reconcile(q, items, Facts{Runs: map[string]Run{"1": {ID: "r1", Status: status}}})
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 0 || items[0].State != ItemRunning || q.State != Active {
			t.Fatalf("%s: changes = %+v states = %s queue = %s", status, changes, states(items), q.State)
		}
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
	items = mustReconcile(t, q, items, Facts{Fresh: true, Children: []model.Child{child("3", "1")}, Runs: runs})
	if got := states(items); got != "1=running 3=waiting 2=removed" {
		t.Fatalf("states = %s", got)
	}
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

func TestCycleHelper(t *testing.T) {
	if c := Cycle(chain()); c != nil {
		t.Fatalf("chain has no cycle, got %v", c)
	}
	c := Cycle([]model.Child{child("1", "3"), child("2", "1"), child("3", "2")})
	if len(c) != 4 || c[0] != c[3] {
		t.Fatalf("cycle = %v", c)
	}
}
