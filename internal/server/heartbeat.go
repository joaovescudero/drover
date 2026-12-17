package server

import (
	"net/http"
	"strings"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

func (s *Server) projectsFor(worker string, wanted []string) []string {
	want := map[string]bool{}
	for _, p := range wanted {
		want[p] = true
	}
	var out []string
	for _, id := range s.projectIDs() {
		b, ok := s.bundle(id)
		if !ok || !b.Project.AllowsHost(worker) {
			continue
		}
		if len(wanted) > 0 && !want[id] {
			continue
		}
		out = append(out, id)
	}
	if s.opts.afterProjectsFor != nil {
		s.opts.afterProjectsFor()
	}
	return out
}

func normOS(goos string) string { return strings.ToLower(strings.TrimSpace(goos)) }

func (s *Server) hHeartbeat(w http.ResponseWriter, r *http.Request) {
	id := workerID(r)
	var hb protocol.HeartbeatRequest
	if err := decode(r, &hb); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	hb.OS = normOS(hb.OS)
	if err := s.store.Heartbeat(id, hb); err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	for _, err := range []error{
		s.store.ReclaimActive(id, hb.ActiveRuns, store.RunLease),
		s.store.RenewLeases(id, hb.ActiveRuns, store.RunLease),
		s.store.RenewCycles(id, hb.AutopilotCycles, store.CycleLease),
		s.store.RenewIngests(id, hb.ActiveIngests),
		s.store.RenewCloses(id, hb.ActiveCloses),
	} {
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
	}
	s.hist.add(id, hb.Stats)
	resp := protocol.HeartbeatResponse{Worker: id, Projects: map[string]string{}}
	ws, err := s.store.WorkerSettings(id)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if ws.Version != "" {
		resp.Settings = &ws
	}
	resp.Update = s.updateFor(id, hb, ws)
	mine := s.projectsFor(id, hb.Projects)
	for _, p := range mine {
		if err := s.store.SetUsage(p, hb.Usage[p]); err != nil {
			s.log.Warn("usage reading not stored", "project", p, "worker", id, "err", err)
		}
	}
	s.notePings(id, mine, hb.Pings)
	for _, p := range mine {
		b, ok := s.bundle(p)
		if !ok {
			continue
		}
		resp.Projects[p] = b.Version
	}
	owned, err := s.ownedProjects(id, mine)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	for _, p := range owned {
		b, ok := s.bundle(p)
		if !ok {
			continue
		}
		if b.Project.Intake.Enabled && b.Project.HasTracker() {
			resp.Intake = append(resp.Intake, p)
			if ts, err := s.store.OpenQueueTargets(p); err != nil {
				s.log.Warn("heartbeat: open queues", "project", p, "err", err)
			} else if len(ts) > 0 {
				if resp.Queues == nil {
					resp.Queues = map[string][]protocol.QueueTarget{}
				}
				resp.Queues[p] = ts
			}
		}
		if b.Project.UsesIngest() {
			resp.Ingest = true
		}
	}
	now := s.opts.now()
	s.heartbeatQuota(mine, now, &resp)
	s.heartbeatAutopilot(owned, &resp)
	s.heartbeatPings(id, owned, &resp, now)
	s.heartbeatLogins(id, &resp)
	var lost []string
	if resp.Close, err = s.store.HasPendingCloses(owned); err == nil {
		if resp.Cancel, err = s.store.CancelledActive(hb.ActiveRuns); err == nil {
			lost, err = s.store.LostActive(id, hb.ActiveRuns)
		}
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	resp.Cancel = append(resp.Cancel, lost...)
	writeJSON(w, resp)
}

type servingWorker struct {
	protocol.Worker
	serves map[string]bool
}

func (s *Server) onlineServing(workers []protocol.Worker) []servingWorker {
	var out []servingWorker
	for _, wk := range workers {
		if !wk.Online {
			continue
		}
		sv := servingWorker{Worker: wk, serves: map[string]bool{}}
		for _, p := range s.projectsFor(wk.ID, wk.Projects) {
			sv.serves[p] = true
		}
		out = append(out, sv)
	}
	return out
}

func owner(serving []servingWorker, project string) string {
	for _, sv := range serving {
		if sv.serves[project] {
			return sv.ID
		}
	}
	return ""
}

func (s *Server) ownedProjects(id string, mine []string) ([]string, error) {
	workers, err := s.store.Workers()
	if err != nil {
		return nil, err
	}
	serving := s.onlineServing(workers)
	var out []string
	for _, p := range mine {
		if owner(serving, p) == id {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *Server) assigned(worker, project string) (*config.Bundle, bool) {
	b, ok := s.bundle(project)
	return b, ok && b.Project.AllowsHost(worker)
}
