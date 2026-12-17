package server

import (
	"cmp"
	"errors"
	"net/http"
	"strings"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
	"github.com/joaovescudero/drover/internal/textutil"
)

func (s *Server) hClose(w http.ResponseWriter, r *http.Request) {
	var req protocol.CloseRequest
	if err := decodeOptional(r, &req); err != nil {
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
	if run.Status != model.StatusFailed {
		httpErr(w, 409, "run not failed")
		return
	}
	if run.ClosedAt != nil {
		if run.CloseStatus != protocol.CloseFailed {
			httpErr(w, 409, "run already closed")
			return
		}
		if err := s.store.RetryClose(run.ID); err != nil {
			s.closeErr(w, err)
			return
		}
		s.event(run.ID, protocol.EventInfo, "close: retrying tracker/PR update")
		w.WriteHeader(204)
		return
	}
	closePR := run.PRURL != ""
	if req.ClosePR != nil {
		closePR = *req.ClosePR
	}
	comment := strings.TrimSpace(req.Comment)
	external, err := s.taskExternal(run)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if err := s.store.CloseRun(run.ID, comment, closePR, external); err != nil {
		s.closeErr(w, err)
		return
	}
	msg := "closed by operator"
	if comment != "" {
		msg += ": " + comment
	}
	s.event(run.ID, protocol.EventInfo, msg)
	w.WriteHeader(204)
}

func (s *Server) closeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpErr(w, 404, "run not found")
	case errors.Is(err, store.ErrNotClosable):
		httpErr(w, 409, "run already closed or no longer failed")
	default:
		httpErr(w, 500, err.Error())
	}
}

func (s *Server) taskExternal(run *protocol.Run) (bool, error) {
	b, ok := s.bundle(run.Project)
	if !ok || !b.Project.HasTracker() {
		return false, nil
	}
	t, err := s.runTask(run)
	return !t.IsInternal(), err
}

func (s *Server) runTask(run *protocol.Run) (model.Task, error) {
	t, err := s.store.RunTask(run.ID)
	if err != nil {
		return t, err
	}
	rs, err := protocol.DecodeRunState(run.State)
	if err != nil {
		return t, err
	}
	st := rs.Task
	t.Origin = cmp.Or(st.Origin, t.Origin)
	t.Internal = t.Internal || st.Internal
	return t, nil
}

func (s *Server) hClaimCloses(w http.ResponseWriter, r *http.Request) {
	id := workerID(r)
	owned, err := s.ownedProjects(id, s.projectsFor(id, nil))
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	list, err := s.store.ClaimCloses(id, owned)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, textutil.NonNil(list))
}

func (s *Server) hCloseResult(w http.ResponseWriter, r *http.Request) {
	var res protocol.CloseResult
	if err := decode(r, &res); err != nil {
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
	wid := workerID(r)
	if _, ok := s.assigned(wid, run.Project); !ok {
		httpErr(w, 409, "close not claimed by this worker")
		return
	}
	if err := s.store.FinishClose(run.ID, wid, res.OK, res.Error, res.Notes, res.Done); errors.Is(err, store.ErrNotFound) {
		httpErr(w, 409, "close not claimed by this worker")
		return
	} else if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if !res.OK {
		s.event(run.ID, protocol.EventError, "close: tracker/PR update failed: "+cmp.Or(res.Error, "unknown error"))
	}
	w.WriteHeader(204)
}
