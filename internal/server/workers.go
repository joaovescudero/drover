package server

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

// historyLen is how many samples a worker's history keeps. Unique samples
// arrive about every 15s (the worker's sampler period), so 90 is ~22 min.
const historyLen = 90

// workerHistory keeps recent CPU/RAM samples per worker, in memory only: a
// server restart starts the charts over. Samples are stamped with the
// server's receive time so a worker with a skewed or jumping clock still
// charts; the worker's own timestamp is kept only to drop the same sample
// sent again by a later heartbeat.
type workerHistory struct {
	mu  sync.Mutex
	m   map[string][]protocol.StatSample
	src map[string]time.Time // last HostStats.At seen per worker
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
			return // same sample sent by two heartbeats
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

var skillNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// validateWorkerSettings checks dashboard/CLI input; projects must exist.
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
	return validateExtras(ws.Skills, ws.MCPServers, "mcp_servers")
}

// validateExtras checks skills and MCP servers (worker and project settings),
// trimming skill names and descriptions in place.
func validateExtras(skills []protocol.Skill, mcp map[string]config.MCPServer, mcpField string) error {
	seen := map[string]bool{}
	for i := range skills {
		sk := &skills[i]
		sk.Name = strings.TrimSpace(sk.Name)
		sk.Description = strings.TrimSpace(sk.Description)
		if !skillNameRe.MatchString(sk.Name) {
			return fmt.Errorf("skills: name %q invalid (lowercase letters, digits and -, up to 64)", sk.Name)
		}
		if seen[sk.Name] {
			return fmt.Errorf("skills: %q appears twice", sk.Name)
		}
		seen[sk.Name] = true
		if len(sk.Description) > 1024 || strings.ContainsAny(sk.Description, "\r\n") {
			return fmt.Errorf("skills.%s: description must be one line, up to 1024 chars", sk.Name)
		}
		if sk.Source != nil {
			if sk.Body != "" {
				return fmt.Errorf("skills.%s: body and source are exclusive", sk.Name)
			}
			if err := validateSkillSource(sk.Source); err != nil {
				return fmt.Errorf("skills.%s: %w", sk.Name, err)
			}
			continue
		}
		if sk.Description == "" {
			return fmt.Errorf("skills.%s: description is required (one line, up to 1024 chars)", sk.Name)
		}
		if strings.TrimSpace(sk.Body) == "" || len(sk.Body) > 64<<10 {
			return fmt.Errorf("skills.%s: instructions are required (up to 64 KB)", sk.Name)
		}
	}
	if len(skills) > 50 || len(mcp) > 50 {
		return fmt.Errorf("at most 50 skills and 50 MCP servers")
	}
	return config.ValidateMCPServers(mcpField, mcp)
}

// validateSkillSource checks an external skill entry, trimming it and
// filling its defaults in place.
func validateSkillSource(src *config.SkillSource) error {
	src.Type = strings.TrimSpace(src.Type)
	src.Run = strings.TrimSpace(src.Run)
	src.URL = strings.TrimSpace(src.URL)
	src.Ref = strings.TrimSpace(src.Ref)
	src.Path = strings.TrimRight(strings.TrimSpace(src.Path), "/")
	switch src.Type {
	case config.SkillSourceCommand:
		if src.Run == "" || len(src.Run) > 4<<10 {
			return errors.New("source.run is required (up to 4 KB)")
		}
		if src.URL != "" || src.Ref != "" || src.Path != "" {
			return errors.New("source.url, ref and path are for type git")
		}
		if src.Timeout == 0 {
			src.Timeout = config.Duration(config.SkillSourceDefaultTimeout)
		}
		if d := src.Timeout.D(); d < 10*time.Second || d > 30*time.Minute {
			return errors.New("source.timeout must be between 10s and 30m")
		}
	case config.SkillSourceGit:
		if src.Run != "" || src.Timeout != 0 {
			return errors.New("source.run and timeout are for type command")
		}
		if src.URL == "" {
			return errors.New("source.url is required")
		}
		kind, err := (&ProjectsSourceConfig{Type: protocol.ProjectSourceGit, URL: src.URL}).urlKind()
		if err != nil || (kind != "https" && kind != "ssh") {
			return errors.New("source.url must be https://, ssh:// or git@host:org/repo.git, without credentials")
		}
		if src.Ref == "" {
			src.Ref = "main"
		}
		if strings.HasPrefix(src.Ref, "-") || strings.ContainsAny(src.Ref, " \t\r\n~^:?*[\\") || strings.Contains(src.Ref, "..") {
			return errors.New("source.ref must be a branch or tag name")
		}
		if filepath.IsAbs(src.Path) || strings.HasPrefix(src.Path, "/") || strings.HasPrefix(src.Path, "\\") || slices.Contains(strings.Split(strings.ReplaceAll(src.Path, "\\", "/"), "/"), "..") {
			return errors.New("source.path must be relative, without ..")
		}
	case "":
		return errors.New("source.type is required (command or git)")
	default:
		return fmt.Errorf("source.type %q invalid (command or git)", src.Type)
	}
	return nil
}

// hWorkerSettings replaces (PUT) or clears (DELETE) a worker's overrides.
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
