package server

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/queue"
	"github.com/joaovescudero/drover/internal/store"
	"github.com/joaovescudero/drover/internal/textutil"
)

func (s *Server) queueConfig(project string) store.QueueConfig {
	b, ok := s.bundle(project)
	if !ok {
		return store.QueueConfig{}
	}
	p := &b.Project
	return store.QueueConfig{HoldLabels: p.Queues.HoldLabels, Route: p.RouteRepo}
}

func (s *Server) advanceQueues() {
	open, err := s.store.OpenQueues()
	if err != nil {
		s.log.Error("list queues", "err", err)
		return
	}
	for id, project := range open {
		s.advanceQueue(id, project)
	}
}

func (s *Server) advanceQueue(id, project string) {
	if err := s.store.AdvanceQueue(id, s.queueConfig(project)); err != nil {
		s.log.Error("advance queue", "queue", id, "err", err)
		s.report(errorReport{Kind: reportProcess, Project: project, Op: "queue", Message: fmt.Sprintf("queue %s: %v", id, err)})
	}
}

func (s *Server) advanceRunQueues(runID string) {
	refs, err := s.store.QueueRefs([]string{runID})
	if err != nil {
		s.log.Error("advance run queues: queue refs", "run", runID, "err", err)
		return
	}
	if refs[runID] == nil {
		return
	}
	q, err := s.store.QueueSummary(refs[runID].ID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.log.Error("advance run queues: queue", "run", runID, "queue", refs[runID].ID, "err", err)
		}
		return
	}
	s.advanceQueue(q.ID, q.Project)
}

func (s *Server) runListView(runs ...*protocol.Run) {
	if len(runs) == 0 {
		return
	}
	s.withQueueRefs(runs...)
	s.withOSAvailability(runs...)
}

func (s *Server) withQueueRefs(runs ...*protocol.Run) {
	ids := make([]string, 0, len(runs))
	for _, r := range runs {
		ids = append(ids, r.ID)
	}
	refs, err := s.store.QueueRefs(ids)
	if err != nil {
		s.log.Error("runs: queue refs", "err", err)
		return
	}
	for _, r := range runs {
		r.Queue = refs[r.ID]
	}
}

func (s *Server) hQueueSnapshot(w http.ResponseWriter, r *http.Request) {
	var snap protocol.QueueSnapshot
	if err := decode(r, &snap); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	q, err := s.store.GetQueue(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "queue not found")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if _, ok := s.assigned(workerID(r), q.Project); !ok {
		httpErr(w, 403, "project not assigned to this worker")
		return
	}
	if err := s.store.SyncQueue(q.ID, snap, s.queueConfig(q.Project)); err != nil {
		s.report(errorReport{Kind: reportProcess, Project: q.Project, Op: "queue", Message: fmt.Sprintf("queue %s: %v", q.ID, err)})
		httpErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(204)
}

func (s *Server) hQueuePropose(w http.ResponseWriter, r *http.Request) {
	var snap protocol.QueueSnapshot
	if err := decode(r, &snap); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	run, err := s.store.GetRun(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "run not found")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if run.WorkerID != workerID(r) {
		httpErr(w, 403, "run not leased by this worker")
		return
	}
	if run.Status != model.StatusRunning {
		httpErr(w, 409, "run is not running")
		return
	}
	c, err := s.store.Control(run.ID)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if c.Cancelled {
		httpErr(w, 409, "run cancel requested")
		return
	}
	q, _, err := s.store.CreateQueue(run.Project, run.TaskKey, run.TaskTitle, run.TaskURL, run.ID, "proposed by run "+run.ID)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if len(snap.Children) > 0 {
		if err := s.store.SyncQueue(q.ID, snap, s.queueConfig(q.Project)); err != nil {
			httpErr(w, 500, err.Error())
			return
		}
	}
	if err := s.store.AddEvents(run.ID, []protocol.Event{{Kind: protocol.EventInfo, Message: "queue " + q.ID + " proposed: approve it in the dashboard or with `drover queue approve " + q.ID + "`"}}); err != nil {
		s.log.Warn("queue propose event not stored", "run", run.ID, "queue", q.ID, "err", err)
	}
	writeJSON(w, protocol.IDResponse{ID: q.ID})
}

func (s *Server) hListQueues(w http.ResponseWriter, r *http.Request) {
	qs, err := s.store.ListQueues(r.URL.Query().Get("project"), r.URL.Query().Get("all") != "")
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, textutil.NonNil(qs))
}

func (s *Server) hGetQueue(w http.ResponseWriter, r *http.Request) {
	q, err := s.store.GetQueue(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "queue not found")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, q)
}

func (s *Server) hCreateQueue(w http.ResponseWriter, r *http.Request) {
	var req protocol.QueueCreate
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	b, ok := s.bundle(req.Project)
	if !ok {
		httpErr(w, 404, "unknown project")
		return
	}
	if req.ParentKey == "" {
		httpErr(w, 400, "parent_key required")
		return
	}
	if !b.Project.HasTracker() {
		httpErr(w, 400, "project has no tracker to read sub-tasks from")
		return
	}
	if !b.Project.Intake.Enabled {
		httpErr(w, 400, "project intake is disabled: no worker polls its tracker, so the queue would never be read")
		return
	}
	q, _, err := s.store.CreateQueue(req.Project, req.ParentKey, "", "", "", "adopted by the operator")
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, q)
}

func (s *Server) hQueueAction(w http.ResponseWriter, r *http.Request) {
	s.queueAction(w, r, r.PathValue("action"), "")
}

func (s *Server) hQueueSkip(w http.ResponseWriter, r *http.Request) {
	s.queueAction(w, r, queue.ActionSkip, r.PathValue("key"))
}

func (s *Server) queueAction(w http.ResponseWriter, r *http.Request, action, item string) {
	var req protocol.QueueAction
	if err := decodeOptional(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	q, err := s.store.GetQueue(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "queue not found")
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	err = s.store.ActQueue(q.ID, action, item, req.Reason, s.queueConfig(q.Project))
	if errors.Is(err, store.ErrQueueAction) {
		httpErr(w, 409, err.Error())
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	q, err = s.store.GetQueue(q.ID)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, q)
}
