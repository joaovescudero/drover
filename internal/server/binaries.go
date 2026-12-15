package server

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/joaovescudero/drover/internal/protocol"
)

// DefaultWorkerBinariesDir is where the Docker image puts the worker
// binaries (drover-<os>-<arch>) that workers update themselves from.
const DefaultWorkerBinariesDir = "/usr/local/share/drover/workers"

var binaryNameRe = regexp.MustCompile(`^drover-([a-z0-9]+)-([a-z0-9]+)$`)

// workerBinary is one OS/arch build served to workers.
type workerBinary struct {
	path string
	sha  string
	size int64
}

// binaryIndex maps "os/arch" to the binary for it, hashed once at boot (the
// image's files do not change while the server runs).
type binaryIndex map[string]workerBinary

// loadBinaries indexes dir. A missing or empty dir yields nil: worker
// auto-update is off.
func loadBinaries(dir string, log *slog.Logger) binaryIndex {
	if dir == "" {
		log.Info("worker auto-update off (worker_binaries_dir is empty)")
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Warn("worker auto-update off: cannot read worker_binaries_dir", "dir", dir, "err", err)
		return nil
	}
	idx := binaryIndex{}
	for _, e := range entries {
		m := binaryNameRe.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, e.Name())
		sha, size, err := fileSHA256(path)
		if err != nil {
			log.Warn("worker binary skipped", "path", path, "err", err)
			continue
		}
		idx[m[1]+"/"+m[2]] = workerBinary{path: path, sha: sha, size: size}
		log.Info("worker binary", "os", m[1], "arch", m[2], "sha256", sha[:12], "bytes", size)
	}
	if len(idx) == 0 {
		log.Warn("worker auto-update off: no drover-<os>-<arch> files", "dir", dir)
		return nil
	}
	return idx
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func (b binaryIndex) get(goos, arch string) (workerBinary, bool) {
	if b == nil || goos == "" || arch == "" {
		return workerBinary{}, false
	}
	wb, ok := b[goos+"/"+arch]
	return wb, ok
}

// hWorkerBinary streams the binary for {os}/{arch}. Only indexed pairs are
// served (the path never comes from the request).
func (s *Server) hWorkerBinary(w http.ResponseWriter, r *http.Request) {
	wb, ok := s.bins.get(r.PathValue("os"), r.PathValue("arch"))
	if !ok {
		httpErr(w, 404, "no worker binary for "+r.PathValue("os")+"/"+r.PathValue("arch"))
		return
	}
	f, err := os.Open(wb.path)
	if err != nil {
		httpErr(w, 500, "worker binary unavailable")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(wb.size, 10))
	w.Header().Set("X-Sha256", wb.sha)
	io.Copy(w, f)
}

// autoUpdateOn is a worker's effective auto_update: the server setting, else
// worker.yaml (as reported; default on).
func autoUpdateOn(ws protocol.WorkerSettings, base *protocol.WorkerConfig) bool {
	if ws.AutoUpdate != nil {
		return *ws.AutoUpdate
	}
	return base == nil || base.AutoUpdate
}

// updateFor decides the heartbeat's Update: the server's binary for the
// worker's OS/arch when its hash differs and auto-update is on, or an
// operator "update now" is pending (consumed here) or still in progress.
func (s *Server) updateFor(id string, hb protocol.HeartbeatRequest, ws protocol.WorkerSettings) *protocol.WorkerUpdate {
	if hb.BinarySHA256 == "" {
		return nil // older worker: cannot update itself
	}
	wb, ok := s.bins.get(hb.OS, hb.Arch)
	if !ok {
		return nil
	}
	if hb.BinarySHA256 == wb.sha {
		s.store.TakeForceUpdate(id) // nothing to force
		return nil
	}
	force, _ := s.store.TakeForceUpdate(id)
	// keep a taken force alive while the worker is still installing it
	if u := hb.Update; u != nil && u.Force && u.Target == wb.sha {
		force = true
	}
	if !force && !autoUpdateOn(ws, hb.Base) {
		return nil
	}
	return &protocol.WorkerUpdate{Version: s.version(), SHA256: wb.sha, Force: force}
}

// decorateUpdate fills the dashboard's update verdict for a worker.
func (s *Server) decorateUpdate(w *protocol.Worker) {
	w.AutoUpdate = autoUpdateOn(w.Settings, w.Base)
	w.ServerVersion = s.version()
	if s.bins == nil || w.LastSeen.IsZero() {
		return
	}
	if w.BinarySHA256 == "" || w.OS == "" {
		w.UpdateState = protocol.WorkerOutdated // older worker
		return
	}
	wb, ok := s.bins.get(w.OS, w.Arch)
	if !ok {
		w.UpdateState = protocol.WorkerNoBinary
		return
	}
	w.ServerSHA256 = wb.sha
	if w.BinarySHA256 == wb.sha {
		w.UpdateState = protocol.WorkerUpdated
		return
	}
	if u := w.Update; u != nil && u.Target == wb.sha {
		switch u.State {
		case protocol.UpdateDownloading, protocol.UpdateApplying:
			w.UpdateState = protocol.WorkerUpdating
			return
		case protocol.UpdateDraining:
			w.UpdateState = protocol.WorkerPending
			return
		case protocol.UpdateFailed:
			if !w.UpdateForce { // a new "update now" retries at once
				w.UpdateState, w.UpdateError = protocol.WorkerFailed, u.Error
				return
			}
		}
	}
	switch {
	case w.UpdateForce:
		w.UpdateState = protocol.WorkerPending
	case !w.AutoUpdate:
		w.UpdateState = protocol.WorkerDisabled
	default:
		w.UpdateState = protocol.WorkerOutdated
	}
}

// hForceUpdate is the operator's "update now": the worker installs the
// server's binary on its next heartbeat without waiting for idle (runs
// executing are interrupted and resume afterwards), even with auto_update off.
func (s *Server) hForceUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.cfg.Workers[id]; !ok {
		httpErr(w, 404, "unknown worker "+id)
		return
	}
	if s.bins == nil {
		httpErr(w, 409, "this server has no worker binaries (worker_binaries_dir)")
		return
	}
	ok, err := s.store.ForceUpdate(id)
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	if !ok {
		httpErr(w, 409, "worker "+id+" never connected")
		return
	}
	s.log.Info("worker update forced", "worker", id)
	writeJSON(w, map[string]bool{"ok": true})
}
