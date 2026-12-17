package server

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

func (s *Server) hRetry(w http.ResponseWriter, r *http.Request) {
	var req protocol.RetryRequest
	if err := decodeOptional(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	run, err := s.store.GetRun(r.PathValue("id"))
	if err != nil {
		statusErr(w, err)
		return
	}
	switch err := s.retryOne(run, req.FromStep, ""); {
	case errors.Is(err, errRunActive), errors.Is(err, store.ErrCloseInProgress):
		httpErr(w, 409, err.Error())
	case err != nil:
		statusErr(w, err)
	default:
		w.WriteHeader(204)
	}
}

var errRunActive = errors.New("run still active")

func (s *Server) retryOne(run *protocol.Run, fromStep, note string) error {
	asked := cmp.Or(fromStep, run.CurrentStep)
	from := protocol.RetryFrom(asked)
	cleared, err := s.store.RetryRun(run.ID, from)
	if errors.Is(err, store.ErrConflict) {
		return errRunActive
	}
	if err != nil {
		return err
	}
	msg := "retry from " + from
	if from == protocol.StepStart {
		msg = "retry from start"
	}
	if note != "" {
		msg += " (" + note + ")"
	}
	s.event(run.ID, protocol.EventInfo, msg)
	if cleared > 0 {
		s.event(run.ID, protocol.EventInfo, fmt.Sprintf("previous decisions cleared (%d)", cleared))
	}
	return nil
}

func (s *Server) hRetryFailed(w http.ResponseWriter, r *http.Request) {
	var req protocol.RetryFailedRequest
	if err := decodeOptional(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if len(req.IDs) > protocol.MaxRetryFailedIDs {
		httpErr(w, 400, fmt.Sprintf("too many ids (max %d)", protocol.MaxRetryFailedIDs))
		return
	}
	resp := protocol.RetryFailedResponse{Retried: []string{}, Skipped: []protocol.RetrySkip{}}
	skip := func(id, reason string) {
		resp.Skipped = append(resp.Skipped, protocol.RetrySkip{ID: id, Reason: reason})
	}
	var runs []*protocol.Run
	if len(req.IDs) > 0 {
		seen := map[string]bool{}
		for _, id := range req.IDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			run, err := s.store.RunSummary(id)
			if err != nil {
				skip(id, "run not found")
				continue
			}
			runs = append(runs, run)
		}
	} else {
		var err error
		if runs, err = s.store.ListOpenFailedRuns(req.Project, req.Source); err != nil {
			httpErr(w, 500, err.Error())
			return
		}
	}
	for _, run := range runs {
		switch {
		case !model.Terminal(run.Status):
			skip(run.ID, errRunActive.Error())
			continue
		case run.Status != model.StatusFailed:
			skip(run.ID, "run not failed ("+run.Status+")")
			continue
		case run.ClosedAt != nil:
			skip(run.ID, "run closed")
			continue
		case req.DryRun:
			resp.Retried = append(resp.Retried, run.ID)
			resp.Runs = append(resp.Runs, run)
			continue
		}
		switch err := s.retryOne(run, "", "bulk"); {
		case errors.Is(err, store.ErrNotFound):
			skip(run.ID, "run not found")
		case errors.Is(err, store.ErrActiveRun):
			skip(run.ID, "another run for the task is active")
		case err != nil:
			skip(run.ID, err.Error())
		default:
			resp.Retried = append(resp.Retried, run.ID)
		}
	}
	s.runListView(resp.Runs...)
	writeJSON(w, resp)
}
