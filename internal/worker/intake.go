package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/clock"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/tracker"
)

func (w *Worker) syncIntake(ctx context.Context, owned []string) {
	if w.draining() {
		owned = nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	want := map[string]bool{}
	for _, p := range owned {
		want[p] = true
		if _, ok := w.intake[p]; !ok {
			ictx, cancel := context.WithCancel(ctx)
			w.intake[p] = cancel
			go w.intakeLoop(ictx, p)
		}
	}
	for p, cancel := range w.intake {
		if !want[p] {
			cancel()
			delete(w.intake, p)
		}
	}
}

func (w *Worker) intakeLoop(ctx context.Context, project string) {
	w.log.Info("intake started", "project", project)
	for ctx.Err() == nil {
		b := w.bundle(project)
		if b == nil {
			clock.Sleep(ctx, 5*time.Second)
			continue
		}
		if err := w.pollTracker(ctx, b); err != nil {
			w.log.Warn("intake poll failed", "project", project, "err", err)
			if ctx.Err() == nil {
				w.errs.failErr("intake", project, "intake poll failed: ", err)
			}
		} else {
			w.errs.ok("intake", project)
		}
		clock.Sleep(ctx, b.Project.Intake.Interval.D())
	}
}

func (w *Worker) pollTracker(ctx context.Context, b *config.Bundle) error {
	tr, _, err := w.projectTracker(b, func(kind, what, content string) {
		w.log.Info("intake write kept internal", "project", b.Project.ID, "kind", kind, "what", what)
	})
	if err != nil {
		return err
	}
	tasks, err := tr.ListReady(ctx)
	if err != nil {
		return err
	}
	qerr := w.syncQueues(ctx, b.Project.ID, tr)
	if len(tasks) == 0 {
		return qerr
	}
	var res protocol.IntakeResponse
	if _, err := w.api.Do(ctx, "POST", "/api/worker/intake", protocol.IntakeRequest{Project: b.Project.ID, Tasks: tasks}, &res); err != nil {
		return err
	}
	if res.Created > 0 {
		w.log.Info("intake created runs", "project", b.Project.ID, "n", res.Created)
	}
	return qerr
}

func (w *Worker) syncQueues(ctx context.Context, project string, tr tracker.Tracker) error {
	w.mu.Lock()
	targets := w.queues[project]
	w.mu.Unlock()
	if len(targets) == 0 {
		return nil
	}
	rel, ok := tr.(tracker.Relations)
	if !ok {
		return fmt.Errorf("queues: tracker %T cannot read sub-tasks", tr)
	}
	var errs []error
	for _, t := range targets {
		parent, kids, err := rel.Children(ctx, t.ParentKey)
		if err != nil {
			errs = append(errs, fmt.Errorf("queue %s: %w", t.ID, err))
			continue
		}
		snap := protocol.QueueSnapshot{Parent: parent, Children: kids}
		if snap.Children == nil {
			snap.Children = []model.Child{}
		}
		if _, err := w.api.Do(ctx, "POST", client.Pathf("/api/worker/queues/%s/snapshot", t.ID), snap, nil); err != nil {
			errs = append(errs, fmt.Errorf("queue %s: %w", t.ID, err))
		}
	}
	return errors.Join(errs...)
}
