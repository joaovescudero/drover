package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

// relTracker is a fakeTracker that can read sub-tasks.
type relTracker struct {
	fakeTracker
	kids []model.Child
}

func (t *relTracker) Children(_ context.Context, key string) (model.Task, []model.Child, error) {
	return model.Task{Key: key, Title: "Parent"}, t.kids, nil
}

// queueReporter is a memReporter that records proposed queues.
type queueReporter struct {
	*memReporter
	proposed []protocol.QueueSnapshot
}

func (r *queueReporter) ProposeQueue(_ context.Context, snap protocol.QueueSnapshot) (string, error) {
	r.proposed = append(r.proposed, snap)
	return "q1", nil
}

const queueFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "split it", output: json}
  - id: queue
    type: queue.propose
    when: "{{if .Steps.implement.queue}}true{{end}}"
    next: done
  - {id: done, type: tracker.comment, with: {body: "done{{if .Steps.queue}} queue={{.Steps.queue.queue}} n={{.Steps.queue.children}}{{end}}"}, next: end}
`

func TestQueuePropose(t *testing.T) {
	kid := func(k string, by ...string) model.Child {
		c := model.Child{Task: model.Task{Key: k}}
		for _, b := range by {
			c.BlockedBy = append(c.BlockedBy, model.Blocker{Key: b})
		}
		return c
	}
	cases := []struct {
		name, out string
		kids      []model.Child
		wantErr   string
		wantBody  string
	}{
		{name: "proposed", out: `{"queue": true}`, kids: []model.Child{kid("2"), kid("3", "2")}, wantBody: "done queue=q1 n=2"},
		{name: "not split", out: `{"queue": false}`, kids: []model.Child{kid("2")}, wantBody: "done"},
		{name: "no sub-tasks", out: `{"queue": true}`, wantErr: "has no sub-tasks"},
		{name: "cycle", out: `{"queue": true}`, kids: []model.Child{kid("2", "3"), kid("3", "2")}, wantErr: "dependency cycle"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ag := &fakeAgent{act: func(string, string) string { return "```json\n" + c.out + "\n```" }}
			e, mem, _ := setup(t, queueFlow, nil, &fakeVCS{origin: newOrigin(t)}, ag)
			tr := &relTracker{kids: c.kids}
			rep := &queueReporter{memReporter: mem}
			e.Tracker, e.Reporter = tr, rep
			status, err := e.Execute(context.Background())
			if c.wantErr != "" {
				if status != protocol.StatusFailed || err == nil || !strings.Contains(err.Error(), c.wantErr) || len(rep.proposed) != 0 {
					t.Fatalf("status=%s err=%v proposed=%d", status, err, len(rep.proposed))
				}
				return
			}
			if status != protocol.StatusSucceeded || err != nil || len(tr.comments) != 1 || tr.comments[0] != c.wantBody {
				t.Fatalf("status=%s err=%v comments=%v\n%s", status, err, tr.comments, strings.Join(mem.events, "\n"))
			}
			if c.name == "proposed" && (len(rep.proposed) != 1 || rep.proposed[0].Parent.Key != "DEMO-1" || len(rep.proposed[0].Children) != 2) {
				t.Fatalf("proposed = %+v", rep.proposed)
			}
		})
	}
}
