package worker

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"os"

	"github.com/joaovescudero/drover/internal/attachments"
	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/workspace"
)

func (w *Worker) triggerIngest(ctx context.Context) {
	w.startPass(ctx, &w.ingests, "", w.processIngest)
}

func (w *Worker) processIngest(ctx context.Context) {
	items := claimBatch(ctx, w, &w.ingests, func(in protocol.Ingest) string { return in.ID })
	for _, in := range items {
		w.processIngestItem(ctx, in)
	}
}

func (w *Worker) processIngestItem(ctx context.Context, in protocol.Ingest) {
	var b *config.Bundle
	res := protocol.IngestResult{}
	err := w.work(ctx, &w.ingests, in.ID, in.Project, func() (any, []any) {
		b = w.bundle(in.Project)
		if b == nil {
			res.Error = "project config not loaded on worker"
		} else {
			in.Title, res.Calls = w.ingestTitle(ctx, b, in)
			if createsExternalTask(b) && !w.stillClaimed(ctx, in) {
				w.log.Warn("ingest claim lost before create", "ingest", in.ID, "project", in.Project)
				return nil, nil
			}
			if t, err := w.createTask(ctx, b, in); err != nil {
				res.Error = w.redactFor(in.Project, err.Error())
			} else {
				res.Task = &t
			}
		}
		return res, []any{"task", taskKey(res), "result_err", res.Error}
	})
	if client.IsConflict(err) && res.Task != nil && !res.Task.Internal {
		w.compensateOrphan(b, in, *res.Task)
	}
}

func taskKey(r protocol.IngestResult) string {
	if r.Task == nil {
		return ""
	}
	return r.Task.Key
}

func createsExternalTask(b *config.Bundle) bool {
	return b.Project.HasTracker() && b.Project.ExternalWrites.Allow(config.WriteTaskCreate)
}

func (w *Worker) stillClaimed(ctx context.Context, in protocol.Ingest) bool {
	rctx, cancel := context.WithTimeout(ctx, resultTimeout)
	defer cancel()
	_, err := w.api.Do(rctx, "POST", client.Pathf("/api/worker/ingest/%s/renew", in.ID), nil, nil)
	return !client.IsConflict(err)
}

const orphanComment = "This task was created by drover ingest %s, but the ingest was completed elsewhere. It is a duplicate and has been closed automatically."

func (w *Worker) compensateOrphan(b *config.Bundle, in protocol.Ingest, t model.Task) {
	w.log.Warn("ingest orphan task", "ingest", in.ID, "project", in.Project, "task", t.Key)
	w.errs.event(protocol.ProcessError{Kind: protocol.ProcessErrorIngest, Project: in.Project, Op: "orphan_task", IngestID: in.ID,
		Message: fmt.Sprintf("ingest %s: claim lost after creating tracker task %s, which is an untracked duplicate", in.ID, t.Key)})
	ctx, cancel := context.WithTimeout(context.Background(), resultTimeout)
	defer cancel()
	warn := func(msg string, err error) {
		w.log.Warn("ingest orphan: "+msg, "ingest", in.ID, "task", t.Key, "err", w.redactFor(in.Project, err.Error()))
	}
	tr, err := w.ingestTracker(b, "ingest orphan kept internal")
	if err != nil {
		warn("tracker unavailable", err)
		return
	}
	if err := tr.Comment(ctx, t.Key, fmt.Sprintf(orphanComment, in.ID)); err != nil {
		warn("comment failed", err)
	}
	to := b.Project.Tracker.CloseTransition()
	if to == "" {
		w.log.Info("ingest orphan: no `closed` transition configured; task status left as is", "ingest", in.ID, "task", t.Key)
		return
	}
	if err := tr.Transition(ctx, t.Key, to); err != nil {
		warn("transition failed", err)
	}
}

func (w *Worker) ingestTracker(b *config.Bundle, recMsg string) (tracker.Tracker, error) {
	tr, _, err := w.projectTracker(b, func(kind, what, content string) {
		w.log.Info(recMsg, "project", b.Project.ID, "kind", kind, "what", what)
	})
	return tr, err
}

func (w *Worker) createTask(ctx context.Context, b *config.Bundle, in protocol.Ingest) (model.Task, error) {
	tr, err := w.ingestTracker(b, "ingest kept internal")
	if err != nil {
		return model.Task{}, err
	}
	desc := in.Briefing + "\n\n---\n_Briefing added via drover ingest (" + in.ID + "). It will be refined before implementation._"
	draft := model.TaskDraft{Title: in.Title, Description: desc, Labels: textutil.MergeUnique(b.Project.Tracker.Create.Labels, in.Labels),
		Warn: func(msg string) { w.log.Warn("ingest", "project", b.Project.ID, "ingest", in.ID, "msg", msg) }}
	if ids := attachments.IDs(in.Briefing); len(ids) > 0 {
		layout := workspace.NewLayout(w.cfg.DataDir, b.Project.ID)
		dir := layout.IngestTmp(in.ID)
		defer os.RemoveAll(dir)
		files, errs := attachments.Materialize(ctx, w.fetcher(), dir, ids)
		for id, err := range errs {
			draft.Warnf("could not download attachment %s: %v", id, err)
		}
		for _, f := range files {
			draft.Attachments = append(draft.Attachments, model.LocalAttachment{ID: f.ID, Name: f.Name, Path: f.Path, Mime: f.Mime})
		}
		draft.WorkDir = dir
	}
	t, err := tr.Create(ctx, draft)
	if errors.Is(err, tracker.ErrKeptInternal) {
		return model.Task{Key: in.InternalKey, Title: in.Title, Description: in.Briefing,
			Labels: draft.Labels, Status: "internal", Internal: true}, nil
	}
	return t, err
}

func (w *Worker) fetcher() attachments.Fetcher { return apiFetcher{w.api} }

type apiFetcher struct{ api *client.Client }

func (f apiFetcher) Fetch(ctx context.Context, id string) (string, string, []byte, error) {
	data, h, err := f.api.GetRaw(ctx, client.Pathf("/api/worker/attachments/%s", id), attachments.MaxSize)
	if err != nil {
		return "", "", nil, err
	}
	name := ""
	if _, p, err := mime.ParseMediaType(h.Get("Content-Disposition")); err == nil {
		name = p["filename"]
	}
	return name, h.Get("Content-Type"), data, nil
}
