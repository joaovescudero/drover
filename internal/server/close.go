package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

// hClose closes a failed run: it stops asking for attention right away and a
// worker of the project then comments on the task, applies the `closed`
// transition and closes the PR (external_writes permitting). Calling it again
// on a closed run whose external part failed retries only that part.
func (s *Server) hClose(w http.ResponseWriter, r *http.Request) {
	var req protocol.CloseRequest
	if err := decode(r, &req); err != nil && !errors.Is(err, io.EOF) {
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
	if run.Status != protocol.StatusFailed {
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
		s.adminEvent(run.ID, "close: retrying tracker/PR update")
		w.WriteHeader(204)
		return
	}
	closePR := run.PRURL != ""
	if req.ClosePR != nil {
		closePR = *req.ClosePR
	}
	comment := strings.TrimSpace(req.Comment)
	if err := s.store.CloseRun(run.ID, comment, closePR, s.taskExternal(run)); err != nil {
		s.closeErr(w, err)
		return
	}
	msg := "closed by operator"
	if comment != "" {
		msg += ": " + comment
	}
	s.adminEvent(run.ID, msg)
	w.WriteHeader(204)
}

func (s *Server) closeErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpErr(w, 404, "run not found")
	case errors.Is(err, store.ErrNotClosable):
		// Lost a race (another close, or a retry): report the current state.
		httpErr(w, 409, "run already closed or no longer failed")
	default:
		httpErr(w, 500, err.Error())
	}
}

// taskExternal reports whether the run's task lives in an external tracker
// (so closing it has something to write there).
func (s *Server) taskExternal(run *protocol.Run) bool {
	b, ok := s.bundle(run.Project)
	if !ok || b.Project.Tracker.Type == "" || b.Project.Tracker.Type == "none" {
		return false
	}
	if tj, err := s.store.TaskJSON(run.ID); err == nil && len(tj) > 0 {
		var t model.Task
		if json.Unmarshal(tj, &t) == nil && t.Internal {
			return false
		}
	}
	var st struct {
		Task struct {
			Internal bool `json:"internal"`
		} `json:"task"`
	}
	if json.Unmarshal(run.State, &st) == nil && st.Task.Internal {
		return false
	}
	return true
}

// hClaimCloses hands the close jobs of the projects this worker owns.
func (s *Server) hClaimCloses(w http.ResponseWriter, r *http.Request) {
	id := workerID(r)
	list, err := s.store.ClaimCloses(id, s.ownedProjects(id, s.projectsFor(id, nil)))
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if list == nil {
		list = []*protocol.CloseJob{}
	}
	writeJSON(w, list)
}

// hCloseResult records the outcome of a close job. Only the worker holding it
// may report; a run retried after the lease expired (close cleared) gets 409.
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
	if !slices.Contains(s.projectsFor(wid, nil), run.Project) {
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
		s.store.AddEvents(run.ID, []protocol.Event{{Kind: "error", Message: "close: tracker/PR update failed: " + nonEmpty(res.Error, "unknown error")}})
	}
	w.WriteHeader(204)
}
