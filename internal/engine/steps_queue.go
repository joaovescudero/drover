package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/queue"
	"github.com/joaovescudero/drover/internal/tracker"
)

// QueueProposer is implemented by reporters that can open a queue on the
// control plane (the worker's reporter).
type QueueProposer interface {
	ProposeQueue(ctx context.Context, snap protocol.QueueSnapshot) (string, error)
}

// stepQueuePropose turns the run's task into a queue: it reads the task's
// sub-tasks and their "blocked by" relations from the tracker, refuses an
// empty plan or a dependency cycle, and opens the queue on the control plane
// in the proposed state (the operator approves it there).
func (e *Engine) stepQueuePropose(ctx context.Context, step config.Step, w map[string]any) (map[string]any, error) {
	rel, ok := tracker.AsRelations(e.Tracker)
	if !ok {
		return nil, fmt.Errorf("queue.propose: the %s tracker cannot read sub-tasks", e.Project.Tracker.Type)
	}
	key := e.State.Task.Key
	parent, kids, err := rel.Children(ctx, key)
	if err != nil {
		return nil, err
	}
	if len(kids) == 0 {
		return nil, failf("queue.propose: %s has no sub-tasks in the tracker; link them as sub-tasks (with \"blocked by\" for the order) and retry", key)
	}
	if c := queue.Cycle(kids); c != nil {
		return nil, failf("queue.propose: dependency cycle between sub-tasks of %s: %s", key, strings.Join(c, " → "))
	}
	p, ok := e.Reporter.(QueueProposer)
	if !ok {
		return nil, fmt.Errorf("queue.propose: this runner cannot open queues")
	}
	id, err := p.ProposeQueue(ctx, protocol.QueueSnapshot{Parent: parent, Children: kids})
	if err != nil {
		return nil, err
	}
	blocked := 0
	for _, k := range kids {
		if len(k.BlockedBy) > 0 {
			blocked++
		}
	}
	e.Reporter.Event(step.ID, "info", fmt.Sprintf("queue %s proposed: %d sub-tasks, %d with blockers; waiting for the operator's approval", id, len(kids), blocked))
	return map[string]any{"queue": id, "children": len(kids), "blocked": blocked}, nil
}
