package server

import (
	"net/http"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

const (
	yieldGrace = 15 * time.Second
)

func (s *Server) hLease(w http.ResponseWriter, r *http.Request) {
	id := workerID(r)
	var req protocol.LeaseRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	req.OS = normOS(req.OS)
	allowed := map[string]bool{}
	for _, p := range s.projectsFor(id, nil) {
		allowed[p] = true
	}
	var projects []string
	limits := map[string]int{}
	for _, p := range req.Projects {
		b, ok := s.bundle(p)
		if !ok || !allowed[p] {
			continue
		}
		projects = append(projects, p)
		limits[p] = b.Project.Intake.MaxConcurrent
	}
	deadline := time.Now().Add(s.opts.leaseWait)
	for {
		run, err := s.store.Lease(id, req.OS, s.leaseOpen(projects, s.opts.now()), store.RunLease, store.RunSticky, limits, s.leaseYield(id))
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		if run != nil {
			task, err := s.store.RunTask(run.ID)
			if err != nil {
				httpErr(w, 500, err.Error())
				return
			}
			s.event(run.ID, protocol.EventInfo, "leased by worker "+id)
			writeJSON(w, protocol.LeaseResponse{Run: run, Task: &task})
			return
		}
		if time.Now().After(deadline) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (s *Server) leaseYield(caller string) store.Yield {
	y := store.Yield{Grace: yieldGrace}
	workers, err := s.store.Workers()
	if err != nil {
		s.log.Error("lease: workers", "err", err)
		return y
	}
	mine := -1
	for _, wk := range workers {
		if wk.ID == caller {
			mine = len(wk.ActiveRuns)
			for _, id := range wk.ActiveRuns {
				if y.Executing == nil {
					y.Executing = map[string]bool{}
				}
				y.Executing[id] = true
			}
		}
	}
	serving := s.onlineServing(workers)
	for _, sv := range serving {
		if sv.ID == caller {
			continue
		}
		for _, p := range s.projectIDs() {
			if !sv.serves[p] {
				if y.Unassigned == nil {
					y.Unassigned = map[string][]string{}
				}
				y.Unassigned[p] = append(y.Unassigned[p], sv.ID)
			}
		}
	}
	if mine < 0 {
		return y
	}
	for _, sv := range serving {
		if sv.ID == caller || len(sv.ActiveRuns) >= sv.Capacity || len(sv.ActiveRuns) >= mine {
			continue
		}
		for p := range sv.serves {
			if y.Projects == nil {
				y.Projects = map[string]map[string]bool{}
			}
			if y.Projects[p] == nil {
				y.Projects[p] = map[string]bool{}
			}
			y.Projects[p][sv.OS] = true
		}
	}
	return y
}
