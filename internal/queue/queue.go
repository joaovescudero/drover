// Package queue is the state machine of task queues. A queue is a parent
// task whose sub-tasks run one after another in the order their tracker
// dependencies set ("blocked by"): a sub-task starts only when every task
// blocking it is done (its PR merged) or skipped by the operator.
//
// The package is pure. The store loads a queue, applies an operator action
// or Reconcile with the latest facts (tracker read, linked runs) and persists
// what comes back. Every state change goes through one transition table, so
// an impossible change is an error, never a silent write, and every change is
// returned as a Change for the queue's history.
package queue

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/joaovescudero/drover/internal/model"
)

// Queue states.
const (
	Proposed  = "proposed"  // plan read from the tracker, waiting for the operator's approval
	Active    = "active"    // approved: free items start on their own
	Paused    = "paused"    // operator paused: no new item starts
	Stalled   = "stalled"   // nothing can move: every pending item waits on a failed or held one
	Done      = "done"      // every item done or skipped
	Cancelled = "cancelled" // rejected or cancelled by the operator
)

// Item states.
const (
	ItemWaiting = "waiting" // a blocker is not done yet
	ItemHeld    = "held"    // the task is not ready (a hold label such as needs-info)
	ItemReady   = "ready"   // free to start, no run yet
	ItemRunning = "running" // a run is active (queued, running, parked on CI/review)
	ItemDone    = "done"    // run succeeded or task closed in the tracker
	ItemFailed  = "failed"  // run failed or was cancelled: retry or skip
	ItemSkipped = "skipped" // operator skipped it: its dependents are free
	ItemRemoved = "removed" // no longer a sub-task of the parent (before it started)
)

var queueNext = map[string][]string{
	Proposed: {Active, Cancelled},
	Active:   {Paused, Stalled, Done, Cancelled},
	Stalled:  {Active, Paused, Done, Cancelled},
	Paused:   {Active, Done, Cancelled},
}

var itemNext = map[string][]string{
	"":          {ItemWaiting},
	ItemWaiting: {ItemReady, ItemHeld, ItemRunning, ItemFailed, ItemDone, ItemSkipped, ItemRemoved},
	ItemHeld:    {ItemWaiting, ItemReady, ItemRunning, ItemFailed, ItemDone, ItemSkipped, ItemRemoved},
	ItemReady:   {ItemWaiting, ItemHeld, ItemRunning, ItemDone, ItemSkipped, ItemRemoved},
	ItemRunning: {ItemDone, ItemFailed},
	ItemFailed:  {ItemRunning, ItemDone, ItemSkipped},
	ItemRemoved: {ItemWaiting},
}

// QueueTerminal reports whether a queue state is final.
func QueueTerminal(s string) bool { return s == Done || s == Cancelled }

// ItemTerminal reports whether an item no longer blocks or waits.
func ItemTerminal(s string) bool { return s == ItemDone || s == ItemSkipped || s == ItemRemoved }

// CanQueue reports whether a queue may move from one state to another.
func CanQueue(from, to string) bool { return slices.Contains(queueNext[from], to) }

// CanItem reports whether an item may move from one state to another.
func CanItem(from, to string) bool { return slices.Contains(itemNext[from], to) }

// Queue is the persisted head of a queue.
type Queue struct {
	ID        string
	Project   string
	ParentKey string
	State     string
	// Problem explains why the plan cannot run as is (a dependency cycle).
	// Approval is refused while it is set.
	Problem string
}

// Item is one sub-task of a queue with the facts last read about it.
type Item struct {
	Key      string
	Position int // order of the sub-task under its parent
	State    string
	Task     model.Task
	// BlockedBy are the keys blocking it: other items or tasks outside the
	// queue. OpenExternal are those outside the queue still open in the
	// tracker at the last read.
	BlockedBy    []string
	OpenExternal []string
	Held         bool // has a hold label
	Closed       bool // done in the tracker
	RunID        string
}

// Run is what the store knows about the run linked to an item.
type Run struct {
	ID     string
	Status string // pending | queued | running | succeeded | failed | cancelled
}

func (r Run) active() bool {
	return r.Status == "pending" || r.Status == "queued" || r.Status == "running"
}

// Change is one recorded state change. Item is empty for the queue itself;
// From == To records a note (a problem found or cleared).
type Change struct {
	Item   string
	From   string
	To     string
	Reason string
}

// Facts are what Reconcile knows besides the persisted state.
type Facts struct {
	// Fresh is set when Children is a new read of the parent's sub-tasks
	// (it may be empty: every sub-task was unlinked).
	Fresh    bool
	Children []model.Child
	// HoldLabels put an item on hold while the task has any of them.
	HoldLabels []string
	// Runs is the run to consider for each item key: the active run for the
	// task, else the run linked before. Missing: no run.
	Runs map[string]Run
}

type machine struct {
	q       *Queue
	items   []*Item
	byKey   map[string]*Item
	changes []Change
}

func newMachine(q *Queue, items []*Item) *machine {
	m := &machine{q: q, items: items, byKey: map[string]*Item{}}
	for _, it := range items {
		m.byKey[it.Key] = it
	}
	return m
}

func (m *machine) setQueue(to, reason string) error {
	if m.q.State == to {
		return nil
	}
	if !CanQueue(m.q.State, to) {
		return fmt.Errorf("queue %s: %s → %s is not allowed", m.q.ID, m.q.State, to)
	}
	m.changes = append(m.changes, Change{From: m.q.State, To: to, Reason: reason})
	m.q.State = to
	return nil
}

func (m *machine) setItem(it *Item, to, reason string) error {
	if it.State == to {
		return nil
	}
	if !CanItem(it.State, to) {
		return fmt.Errorf("queue %s: item %s: %s → %s is not allowed", m.q.ID, it.Key, it.State, to)
	}
	m.changes = append(m.changes, Change{Item: it.Key, From: it.State, To: to, Reason: reason})
	it.State = to
	return nil
}

// Reconcile brings a queue in line with the facts: merges a fresh tracker
// read (new, re-linked and unlinked sub-tasks, blockers, hold labels,
// closed tasks), follows each item's run, frees items whose blockers are all
// done and derives the queue state. It returns the items (new ones appended)
// and the changes made. A terminal queue is left untouched.
func Reconcile(q *Queue, items []*Item, f Facts) ([]*Item, []Change, error) {
	if QueueTerminal(q.State) {
		return items, nil, nil
	}
	m := newMachine(q, items)
	if f.Fresh {
		if err := m.merge(f.Children, f.HoldLabels); err != nil {
			return m.items, m.changes, err
		}
	}
	m.checkCycles()
	for _, it := range m.items {
		if err := m.step(it, f.Runs[it.Key]); err != nil {
			return m.items, m.changes, err
		}
	}
	if err := m.deriveQueue(); err != nil {
		return m.items, m.changes, err
	}
	sort.SliceStable(m.items, func(i, j int) bool { return m.items[i].Position < m.items[j].Position })
	return m.items, m.changes, nil
}

func (m *machine) merge(children []model.Child, holdLabels []string) error {
	seen := map[string]bool{}
	for _, c := range children {
		seen[c.Task.Key] = true
	}
	for i, c := range children {
		k := c.Task.Key
		it := m.byKey[k]
		if it == nil {
			it = &Item{Key: k}
			m.items = append(m.items, it)
			m.byKey[k] = it
			if err := m.setItem(it, ItemWaiting, "sub-task of "+m.q.ParentKey); err != nil {
				return err
			}
		} else if it.State == ItemRemoved {
			if err := m.setItem(it, ItemWaiting, "linked to "+m.q.ParentKey+" again"); err != nil {
				return err
			}
		}
		it.Position = i + 1
		it.Task = c.Task
		it.Closed = c.Closed
		it.Held = hasAny(c.Task.Labels, holdLabels)
		it.BlockedBy, it.OpenExternal = nil, nil
		for _, b := range c.BlockedBy {
			if b.Key == k || slices.Contains(it.BlockedBy, b.Key) {
				continue
			}
			it.BlockedBy = append(it.BlockedBy, b.Key)
			if !seen[b.Key] && !b.Closed {
				it.OpenExternal = append(it.OpenExternal, b.Key)
			}
		}
	}
	for _, it := range m.items {
		if seen[it.Key] {
			continue
		}
		// Invariant: only an item that has not started leaves the queue.
		if it.State == ItemWaiting || it.State == ItemHeld || it.State == ItemReady {
			if err := m.setItem(it, ItemRemoved, "no longer a sub-task of "+m.q.ParentKey); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasAny(labels, want []string) bool {
	for _, l := range labels {
		for _, w := range want {
			if strings.EqualFold(l, w) {
				return true
			}
		}
	}
	return false
}

// member returns the item for key when it is part of the queue (not removed).
func (m *machine) member(key string) *Item {
	if it := m.byKey[key]; it != nil && it.State != ItemRemoved {
		return it
	}
	return nil
}

// pendingBlockers lists the blockers of it that are not done yet.
func (m *machine) pendingBlockers(it *Item) []string {
	var out []string
	for _, b := range it.BlockedBy {
		if o := m.member(b); o != nil {
			if o.State != ItemDone && o.State != ItemSkipped {
				out = append(out, b)
			}
		} else if slices.Contains(it.OpenExternal, b) {
			out = append(out, b)
		}
	}
	return out
}

// step moves one item according to its run and its blockers.
func (m *machine) step(it *Item, run Run) error {
	if ItemTerminal(it.State) {
		return nil
	}
	if run.ID != "" {
		it.RunID = run.ID
	}
	switch {
	case run.ID != "" && run.Status == "succeeded":
		return m.setItem(it, ItemDone, "run "+run.ID+" succeeded")
	case it.Closed:
		return m.setItem(it, ItemDone, "closed in the tracker")
	case run.ID != "" && run.active():
		return m.setItem(it, ItemRunning, "run "+run.ID+" "+run.Status)
	case run.ID != "" && (run.Status == "failed" || run.Status == "cancelled"):
		return m.setItem(it, ItemFailed, "run "+run.ID+" "+run.Status)
	case it.State == ItemRunning || it.State == ItemFailed:
		// No run to follow (should not happen): keep the state until one shows up.
		return nil
	}
	if it.Held {
		return m.setItem(it, ItemHeld, "on hold in the tracker")
	}
	if p := m.pendingBlockers(it); len(p) > 0 {
		return m.setItem(it, ItemWaiting, "blocked by "+strings.Join(p, ", "))
	}
	return m.setItem(it, ItemReady, "every blocker done")
}

func (m *machine) deriveQueue() error {
	if m.q.State == Proposed {
		return nil
	}
	live, finished, progressing := 0, 0, false
	for _, it := range m.items {
		if it.State == ItemRemoved {
			continue
		}
		live++
		switch it.State {
		case ItemDone, ItemSkipped:
			finished++
		case ItemReady, ItemRunning:
			progressing = true
		}
	}
	if live > 0 && finished == live {
		return m.setQueue(Done, "every item done")
	}
	switch {
	case m.q.State == Active && !progressing:
		return m.setQueue(Stalled, m.stallReason())
	case m.q.State == Stalled && progressing:
		return m.setQueue(Active, "an item can move again")
	}
	return nil
}

func (m *machine) stallReason() string {
	var failed, held []string
	for _, it := range m.items {
		switch it.State {
		case ItemFailed:
			failed = append(failed, it.Key)
		case ItemHeld:
			held = append(held, it.Key)
		}
	}
	var parts []string
	if len(failed) > 0 {
		parts = append(parts, "failed: "+strings.Join(failed, ", "))
	}
	if len(held) > 0 {
		parts = append(parts, "on hold: "+strings.Join(held, ", "))
	}
	if m.q.Problem != "" {
		parts = append(parts, m.q.Problem)
	}
	if len(parts) == 0 {
		return "no item can start"
	}
	return "no item can start (" + strings.Join(parts, "; ") + ")"
}

// checkCycles sets or clears q.Problem from the dependencies between items.
func (m *machine) checkCycles() {
	prob := ""
	if c := m.cycle(); len(c) > 0 {
		prob = "dependency cycle: " + strings.Join(c, " → ")
	}
	if prob != m.q.Problem {
		reason := prob
		if prob == "" {
			reason = "dependency cycle resolved"
		}
		m.changes = append(m.changes, Change{From: m.q.State, To: m.q.State, Reason: reason})
		m.q.Problem = prob
	}
}

// cycle returns one dependency cycle among the queue's items (first key
// repeated at the end), or nil.
func (m *machine) cycle() []string {
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var stack []string
	var found []string
	var visit func(k string) bool
	visit = func(k string) bool {
		color[k] = grey
		stack = append(stack, k)
		it := m.member(k)
		for _, b := range it.BlockedBy {
			if m.member(b) == nil {
				continue
			}
			switch color[b] {
			case grey:
				i := slices.Index(stack, b)
				found = append(append([]string{}, stack[i:]...), b)
				return true
			case white:
				if visit(b) {
					return true
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[k] = black
		return false
	}
	for _, it := range m.items {
		if it.State == ItemRemoved || color[it.Key] != white {
			continue
		}
		if visit(it.Key) {
			return found
		}
	}
	return nil
}

// Cycle reports a dependency cycle among children (nil: none). Used to
// refuse a proposal before the queue exists.
func Cycle(children []model.Child) []string {
	q := &Queue{}
	m := newMachine(q, nil)
	for _, c := range children {
		it := &Item{Key: c.Task.Key, State: ItemWaiting}
		for _, b := range c.BlockedBy {
			it.BlockedBy = append(it.BlockedBy, b.Key)
		}
		m.items = append(m.items, it)
		m.byKey[it.Key] = it
	}
	return m.cycle()
}

// Startable returns the items to start now, in queue order: ready items of
// an active queue.
func Startable(q *Queue, items []*Item) []*Item {
	if q.State != Active {
		return nil
	}
	var out []*Item
	for _, it := range items {
		if it.State == ItemReady {
			out = append(out, it)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Position < out[j].Position })
	return out
}

// Started links a run to a ready item.
func Started(q *Queue, it *Item, runID, reason string) (Change, error) {
	m := newMachine(q, []*Item{it})
	if it.State != ItemReady {
		return Change{}, fmt.Errorf("queue %s: item %s is %s, not ready", q.ID, it.Key, it.State)
	}
	it.RunID = runID
	err := m.setItem(it, ItemRunning, reason)
	return last(m.changes), err
}

func last(c []Change) Change {
	if len(c) == 0 {
		return Change{}
	}
	return c[len(c)-1]
}

// Operator actions.
const (
	ActionApprove = "approve"
	ActionPause   = "pause"
	ActionResume  = "resume"
	ActionCancel  = "cancel"
	ActionSkip    = "skip"
)

// Act applies an operator action. Skip needs the item key. Run Reconcile
// afterwards to derive the consequences (free items, queue state).
func Act(q *Queue, items []*Item, action, itemKey, reason string) ([]Change, error) {
	m := newMachine(q, items)
	if QueueTerminal(q.State) {
		return nil, fmt.Errorf("queue %s is %s", q.ID, q.State)
	}
	why := func(def string) string {
		if reason != "" {
			return def + ": " + reason
		}
		return def
	}
	var err error
	switch action {
	case ActionApprove:
		if q.State != Proposed {
			return nil, fmt.Errorf("queue %s is %s, not waiting for approval", q.ID, q.State)
		}
		if q.Problem != "" {
			return nil, fmt.Errorf("queue %s cannot run: %s", q.ID, q.Problem)
		}
		live := 0
		for _, it := range items {
			if it.State != ItemRemoved {
				live++
			}
		}
		if live == 0 {
			return nil, fmt.Errorf("queue %s has no sub-tasks yet (the tracker was not read, or the parent has none)", q.ID)
		}
		err = m.setQueue(Active, why("approved"))
	case ActionPause:
		if q.State != Active && q.State != Stalled {
			return nil, fmt.Errorf("queue %s is %s: only an active or stalled queue can be paused", q.ID, q.State)
		}
		err = m.setQueue(Paused, why("paused"))
	case ActionResume:
		if q.State != Paused {
			return nil, fmt.Errorf("queue %s is %s, not paused", q.ID, q.State)
		}
		err = m.setQueue(Active, why("resumed"))
	case ActionCancel:
		err = m.setQueue(Cancelled, why("cancelled"))
	case ActionSkip:
		it := m.byKey[itemKey]
		if it == nil || it.State == ItemRemoved {
			return nil, fmt.Errorf("queue %s has no item %s", q.ID, itemKey)
		}
		if it.State == ItemRunning {
			return nil, fmt.Errorf("item %s is running: cancel its run first", itemKey)
		}
		if ItemTerminal(it.State) {
			return nil, fmt.Errorf("item %s is already %s", itemKey, it.State)
		}
		err = m.setItem(it, ItemSkipped, why("skipped by the operator"))
	default:
		return nil, fmt.Errorf("unknown queue action %q", action)
	}
	return m.changes, err
}
