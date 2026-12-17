package server

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
)

// historyLen is how many samples a worker's history keeps. Unique samples
// arrive about every 15s (the worker's sampler period), so 90 is ~22 min.
const historyLen = 90

type workerHistory struct {
	mu  sync.Mutex
	m   map[string][]protocol.StatSample
	src map[string]time.Time
}

func (h *workerHistory) add(id string, st *protocol.HostStats) {
	if st == nil {
		return
	}
	smp := protocol.StatSample{CPU: st.CPUPct}
	if st.MemTotal > 0 {
		smp.Mem = 100 * float64(st.MemUsed) / float64(st.MemTotal)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.m == nil {
		h.m = map[string][]protocol.StatSample{}
		h.src = map[string]time.Time{}
	}
	if !st.At.IsZero() {
		if st.At.Equal(h.src[id]) {
			return
		}
		h.src[id] = st.At
	}
	smp.At = time.Now().UTC()
	l := append(h.m[id], smp)
	if len(l) > historyLen {
		l = append(l[:0:0], l[len(l)-historyLen:]...)
	}
	h.m[id] = l
}

func (h *workerHistory) get(id string) []protocol.StatSample {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.m[id])
}

func (s *Server) validateWorkerSettings(ws *protocol.WorkerSettings) error {
	if ws.Capacity != nil && (*ws.Capacity < 1 || *ws.Capacity > 200) {
		return fmt.Errorf("capacity must be between 1 and 200")
	}
	if ws.AgentSlots != nil && (*ws.AgentSlots < 1 || *ws.AgentSlots > 64) {
		return fmt.Errorf("agent_slots must be between 1 and 64")
	}
	if ws.Projects != nil {
		s.mu.RLock()
		for _, p := range *ws.Projects {
			if _, ok := s.projects[p]; !ok {
				s.mu.RUnlock()
				return fmt.Errorf("projects: unknown project %q", p)
			}
		}
		s.mu.RUnlock()
		ps := slices.Compact(slices.Sorted(slices.Values(*ws.Projects)))
		ws.Projects = &ps
	}
	return config.ValidateExtras(ws.Skills, ws.MCPServers)
}

func (s *Server) hWorkerSettings(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.cfg.Workers[id]; !ok {
		httpErr(w, 404, "unknown worker "+id)
		return
	}
	var ws protocol.WorkerSettings
	if r.Method == http.MethodPut {
		if err := decode(r, &ws); err != nil {
			httpErr(w, 400, err.Error())
			return
		}
		if err := s.validateWorkerSettings(&ws); err != nil {
			httpErr(w, 400, err.Error())
			return
		}
	}
	out, err := s.store.SetWorkerSettings(id, ws)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	s.log.Info("worker settings saved", "worker", id, "version", out.Version)
	writeJSON(w, out)
}

func (s *Server) hWorkers(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workerList()
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, ws)
}

func (s *Server) workerList() ([]protocol.Worker, error) {
	ws, err := s.store.Workers()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for i := range ws {
		seen[ws[i].ID] = true
		ws[i].History = s.hist.get(ws[i].ID)
		s.decorateUpdate(&ws[i])
	}
	for _, id := range slices.Sorted(maps.Keys(s.cfg.Workers)) {
		if !seen[id] {
			st, err := s.store.WorkerSettings(id)
			if err != nil {
				return nil, err
			}
			nw := protocol.Worker{ID: id, Settings: st, Projects: []string{}, ActiveRuns: []string{}}
			s.decorateUpdate(&nw)
			ws = append(ws, nw)
		}
	}
	ws = textutil.NonNil(ws)
	return ws, nil
}
