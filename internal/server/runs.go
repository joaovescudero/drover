package server

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
	"github.com/joaovescudero/drover/internal/textutil"
)

func (s *Server) hIntake(w http.ResponseWriter, r *http.Request) {
	var req protocol.IntakeRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	b, ok := s.assigned(workerID(r), req.Project)
	if !ok {
		httpErr(w, 403, "project not assigned to this worker")
		return
	}
	status := model.StatusPending
	if b.Project.Intake.AutoStart {
		status = model.StatusQueued
	}
	created := 0
	queued, err := s.store.QueuedTaskKeys(req.Project)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	for _, t := range req.Tasks {
		if queued[t.Key] {
			continue
		}
		run, err := s.store.CreateRunIfUnseen(store.NewRun{Project: req.Project, Task: t, Repo: b.Project.RouteRepo(t), Status: status})
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		if run != nil {
			created++
			s.event(run.ID, protocol.EventInfo, "discovered by intake on "+workerID(r))
		}
	}
	writeJSON(w, protocol.IntakeResponse{Created: created})
}

func (s *Server) hRunUpdate(w http.ResponseWriter, r *http.Request) {
	var u protocol.RunUpdate
	if err := decode(r, &u); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if !model.WorkerReportable(u.Status) {
		httpErr(w, 400, fmt.Sprintf("invalid status %q: worker may only report running or a terminal status", u.Status))
		return
	}
	id := r.PathValue("id")
	prevKey := s.pushPrevKey(id, u)
	if err := s.store.UpdateRun(id, workerID(r), u); errors.Is(err, store.ErrNotFound) {
		httpErr(w, 409, err.Error())
		return
	} else if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(204)
	s.pushAfterUpdate(id, u, prevKey)
	if model.Terminal(u.Status) {
		if err := s.store.ClearCancel(id); err != nil {
			s.log.Warn("clear cancel", "run", id, "err", err)
		}
		s.reportRunFailure(id, workerID(r), u)
		s.advanceRunQueues(id)
	}
}

func (s *Server) hAddEvents(w http.ResponseWriter, r *http.Request) {
	var evs []protocol.Event
	if err := decode(r, &evs); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		statusErr(w, err)
		return
	}
	closing := false
	if run.WorkerID != workerID(r) {
		closing, err = s.store.ClosingBy(run.ID, workerID(r))
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
	}
	if run.WorkerID != workerID(r) && !closing {
		httpErr(w, 403, "run not leased by this worker")
		return
	}
	if err := s.store.AddEvents(run.ID, evs); err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	w.WriteHeader(204)
}

func (s *Server) hControl(w http.ResponseWriter, r *http.Request) {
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
	c, err := s.store.Control(run.ID)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, c)
}

func (s *Server) hListRuns(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	q := r.URL.Query()
	runs, err := s.store.ListRuns(q.Get("project"), q.Get("status"), q.Get("source"), limit)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	runs = textutil.NonNil(runs)
	s.runListView(runs...)
	writeJSON(w, runs)
}

func (s *Server) withOSAvailability(runs ...*protocol.Run) {
	need := false
	for _, r := range runs {
		if r.Status == model.StatusQueued && r.RequiresOS != "" {
			need = true
			break
		}
	}
	if !need {
		return
	}
	ws, err := s.store.Workers()
	if err != nil {
		s.log.Error("runs: os availability", "err", err)
		return
	}
	avail := map[string]map[string]bool{}
	for _, sv := range s.onlineServing(ws) {
		if sv.OS == "" {
			continue
		}
		if avail[sv.OS] == nil {
			avail[sv.OS] = map[string]bool{}
		}
		for p := range sv.serves {
			avail[sv.OS][p] = true
		}
	}
	for _, r := range runs {
		if r.Status == model.StatusQueued && r.RequiresOS != "" {
			r.OSUnavailable = !avail[r.RequiresOS][r.Project]
		}
	}
}

func (s *Server) hRequeueOS(w http.ResponseWriter, r *http.Request) {
	var req protocol.RequeueOSRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if !model.ValidGOOS(req.RequiresOS) {
		httpErr(w, 400, fmt.Sprintf("invalid requires_os %q (%s or %s)", req.RequiresOS, model.OSDarwin, model.OSLinux))
		return
	}
	requeue := req.Requeue == nil || *req.Requeue
	err := s.store.RequeueForOS(r.PathValue("id"), workerID(r), req.RequiresOS, requeue)
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpErr(w, 404, "run not found")
	case errors.Is(err, store.ErrNotLeased):
		httpErr(w, 409, "run is not running on this worker")
	case err != nil:
		httpErr(w, 500, err.Error())
	default:
		w.WriteHeader(204)
	}
}

func (s *Server) hCreateRun(w http.ResponseWriter, r *http.Request) {
	var req protocol.CreateRunRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	b, ok := s.bundle(req.Project)
	if !ok || req.TaskKey == "" {
		httpErr(w, 400, "unknown project or empty task_key")
		return
	}
	if req.Repo != "" {
		if _, ok := b.Project.Repo(req.Repo); !ok {
			httpErr(w, 400, "unknown repo")
			return
		}
	}
	status := model.StatusPending
	if req.Start {
		status = model.StatusQueued
	}
	run, err := s.store.CreateRun(store.NewRun{Project: req.Project, Task: model.Task{Key: req.TaskKey}, Repo: req.Repo, Status: status})
	if errors.Is(err, store.ErrActiveRun) {
		httpErr(w, 409, err.Error())
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	s.event(run.ID, protocol.EventInfo, "created manually")
	writeJSON(w, run)
}

func (s *Server) hGetRun(w http.ResponseWriter, r *http.Request) {
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		statusErr(w, err)
		return
	}
	s.withQueueRefs(run)
	s.withOSAvailability(run)
	c, err := s.store.Control(run.ID)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	resp := protocol.RunDetail{Run: run, Control: c, ApprovalKey: run.PendingKey()}
	if d, ok := c.Decisions[resp.ApprovalKey]; ok && resp.ApprovalKey != "" {
		resp.ApprovalKey = ""
		resp.DecisionPending = &protocol.DecisionPending{Key: d.Key, Approved: d.Approved, Changes: d.Changes, At: d.At}
	}
	writeJSON(w, resp)
}

func (s *Server) hEvents(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	evs, err := s.store.Events(r.PathValue("id"), after, 2000)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, textutil.NonNil(evs))
}

func (s *Server) event(runID, kind, msg string) {
	if runID == "" {
		return
	}
	if err := s.store.AddEvents(runID, []protocol.Event{{Kind: kind, Message: msg}}); err != nil {
		s.log.Warn("add run event", "run", runID, "err", err)
	}
}

func (s *Server) hStart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	err := s.store.SetStatus(id, []string{model.StatusPending}, model.StatusQueued, "")
	if errors.Is(err, store.ErrConflict) {
		httpErr(w, 409, "run is not pending")
		return
	}
	if err != nil {
		statusErr(w, err)
		return
	}
	s.event(id, protocol.EventInfo, "started from dashboard")
	w.WriteHeader(204)
}

func (s *Server) hCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	idle := []string{model.StatusPending, model.StatusQueued}
	for attempt := 0; ; attempt++ {
		err := s.store.SetStatus(id, idle, model.StatusCancelled, "cancelled")
		if err == nil {
			break
		}
		if !errors.Is(err, store.ErrConflict) {
			statusErr(w, err)
			return
		}
		run, err := s.store.GetRun(id)
		if err != nil {
			statusErr(w, err)
			return
		}
		if run.Status == model.StatusRunning {
			err := s.store.Cancel(id)
			if err == nil {
				break
			}
			if !errors.Is(err, store.ErrConflict) {
				statusErr(w, err)
				return
			}
			if run, err = s.store.GetRun(id); err != nil {
				statusErr(w, err)
				return
			}
		}
		if model.Terminal(run.Status) {
			httpErr(w, 409, "run already finished")
			return
		}
		if attempt > 0 {
			httpErr(w, 409, "run status changed; try again")
			return
		}
	}
	s.event(id, protocol.EventInfo, "cancel requested")
	w.WriteHeader(204)
}

func (s *Server) hDecision(w http.ResponseWriter, r *http.Request) {
	var d protocol.Decision
	if err := decode(r, &d); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if d.Changes {
		d.Comment = strings.TrimSpace(d.Comment)
		if d.Comment == "" {
			httpErr(w, 400, "changes requires a comment with the feedback")
			return
		}
		d.Approved = false
	}
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		statusErr(w, err)
		return
	}
	want := run.PendingKey()
	if want == "" || run.Status != model.StatusRunning {
		httpErr(w, 409, "run is not waiting for approval or answers")
		return
	}
	if d.Key != "" && d.Key != want {
		httpErr(w, 409, fmt.Sprintf("decision key %q is stale; run is waiting for %q", d.Key, want))
		return
	}
	if d.Changes && !run.AcceptsChanges() {
		httpErr(w, 409, "this gate does not accept change requests")
		return
	}
	d.Key, d.RunID = want, run.ID
	ok, err := s.store.Decide(d)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if !ok {
		httpErr(w, 409, fmt.Sprintf("a decision was already recorded for %q", want))
		return
	}
	verb := "approved"
	switch {
	case d.Changes:
		verb = "changes requested"
	case !d.Approved:
		verb = "rejected"
	}
	s.event(run.ID, protocol.EventInfo, fmt.Sprintf("%s %s: %s", d.Key, verb, d.Comment))
	w.WriteHeader(204)
}

func (s *Server) hSetRepo(w http.ResponseWriter, r *http.Request) {
	var req protocol.SetRepoRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		statusErr(w, err)
		return
	}
	b, ok := s.bundle(run.Project)
	if !ok {
		httpErr(w, 400, "project not loaded")
		return
	}
	if _, ok := b.Project.Repo(req.Repo); !ok {
		httpErr(w, 400, "unknown repo")
		return
	}
	if run.Status != model.StatusPending && run.Status != model.StatusQueued {
		httpErr(w, 409, "cannot change repo: run is "+run.Status+" (only pending/queued runs)")
		return
	}
	switch err := s.store.SetRepo(run.ID, req.Repo); {
	case errors.Is(err, store.ErrNotFound):
		httpErr(w, 404, err.Error())
		return
	case errors.Is(err, store.ErrRepoLocked):
		httpErr(w, 409, "run status changed; cannot change repo")
		return
	case err != nil:
		httpErr(w, 500, err.Error())
		return
	}
	s.event(run.ID, protocol.EventInfo, "repo set to "+req.Repo)
	w.WriteHeader(204)
}
