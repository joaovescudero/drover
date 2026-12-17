package server

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
	"github.com/joaovescudero/drover/internal/textutil"
)

const (
	transferTTL        = 10 * time.Minute
	transferRetention  = 24 * time.Hour
	transferMaxPending = 10
	transferMaxPayload = 256 << 10
	transferMaxBody    = 1 << 14
	transferPubkeyLen  = 32
	transferForbidden  = "forbidden"
)

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (p *pairedTokens) active(id string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, wid := range p.byHash {
		if wid == id {
			return true
		}
	}
	return false
}

func (s *Server) activeWorker(id string) bool {
	return s.configWorker(id) || s.paired.active(id)
}

func (s *Server) assignedTo(worker, project string) bool {
	_, ok := s.assigned(worker, project)
	return ok
}

func publicTransfer(t protocol.SecretTransfer) protocol.SecretTransfer {
	t.Pubkey, t.Ciphertext = "", ""
	return t
}

func validTransferKeys(keys []string) bool {
	seen := map[string]bool{}
	for _, k := range keys {
		if !envKeyRe.MatchString(k) || seen[k] {
			return false
		}
		seen[k] = true
	}
	return true
}

func (s *Server) hCreateSecretTransfer(w http.ResponseWriter, r *http.Request) {
	me := workerID(r)
	var req protocol.SecretTransferRequest
	if err := decodeLimited(w, r, transferMaxBody, &req); err != nil {
		httpErr(w, 400, "invalid request body")
		return
	}
	if req.SrcWorker == "" || req.SrcProject == "" || req.DstProject == "" {
		httpErr(w, 400, "src_worker, src_project and dst_project are required")
		return
	}
	if !validTransferKeys(req.Keys) {
		httpErr(w, 400, "keys must be unique env var names ([A-Za-z_][A-Za-z0-9_]*)")
		return
	}
	if pub, err := base64.StdEncoding.DecodeString(req.Pubkey); err != nil || len(pub) != transferPubkeyLen {
		httpErr(w, 400, "pubkey must be 32 bytes in base64")
		return
	}
	if req.SrcWorker == me && req.SrcProject == req.DstProject {
		httpErr(w, 400, "source and destination are the same worker and project")
		return
	}
	if !s.assignedTo(me, req.DstProject) || !s.activeWorker(req.SrcWorker) || !s.assignedTo(req.SrcWorker, req.SrcProject) {
		httpErr(w, 403, transferForbidden)
		return
	}
	t, err := s.store.CreateSecretTransfer(store.NewSecretTransfer{SrcWorker: req.SrcWorker, SrcProject: req.SrcProject,
		DstWorker: me, DstProject: req.DstProject, Keys: textutil.NonNil(req.Keys), Pubkey: req.Pubkey,
		ExpiresAt: s.opts.now().Add(transferTTL)}, transferMaxPending)
	if errors.Is(err, store.ErrTooManyTransfers) {
		httpErr(w, http.StatusTooManyRequests, "too many pending secret transfers for this worker")
		return
	}
	if err != nil {
		s.log.Error("create secret transfer", "err", err)
		httpErr(w, 500, "internal error")
		return
	}
	s.logTransfer("secret transfer requested", t)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, t)
}

func (s *Server) logTransfer(msg string, t protocol.SecretTransfer) {
	s.log.Info(msg, "transfer", t.ID, "src_worker", t.SrcWorker, "src_project", t.SrcProject,
		"dst_worker", t.DstWorker, "dst_project", t.DstProject, "status", t.Status)
}

func (s *Server) hPendingSecretTransfers(w http.ResponseWriter, r *http.Request) {
	me := workerID(r)
	ts, err := s.store.PendingSecretTransfersFrom(me)
	if err != nil {
		s.log.Error("list secret transfers", "err", err)
		httpErr(w, 500, "internal error")
		return
	}
	out := []protocol.SecretTransfer{}
	for _, t := range ts {
		if s.assignedTo(me, t.SrcProject) {
			t.Ciphertext = ""
			out = append(out, t)
		}
	}
	writeJSON(w, out)
}

type transferRole struct{ src, dst bool }

func (s *Server) transferFor(w http.ResponseWriter, r *http.Request) (protocol.SecretTransfer, transferRole, bool) {
	me := workerID(r)
	t, err := s.store.SecretTransfer(r.PathValue("id"))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Error("load secret transfer", "err", err)
		httpErr(w, 500, "internal error")
		return t, transferRole{}, false
	}
	role := transferRole{
		src: err == nil && t.SrcWorker == me && s.assignedTo(me, t.SrcProject),
		dst: err == nil && t.DstWorker == me && s.assignedTo(me, t.DstProject),
	}
	if !role.src && !role.dst {
		httpErr(w, 403, transferForbidden)
		return t, role, false
	}
	return t, role, true
}

func (s *Server) hGetSecretTransfer(w http.ResponseWriter, r *http.Request) {
	t, role, ok := s.transferFor(w, r)
	if !ok {
		return
	}
	if !role.dst {
		t.Ciphertext = ""
	}
	writeJSON(w, t)
}

func (s *Server) hSecretTransferAction(w http.ResponseWriter, r *http.Request) {
	t, role, ok := s.transferFor(w, r)
	if !ok {
		return
	}
	switch r.PathValue("action") {
	case "payload":
		if !role.src {
			httpErr(w, 403, transferForbidden)
			return
		}
		s.setTransferPayload(w, r, t)
	case "reject":
		if !role.src {
			httpErr(w, 403, transferForbidden)
			return
		}
		s.finishTransfer(w, t, protocol.SecretTransferRejected, protocol.SecretTransferPending)
	case "ack":
		if !role.dst {
			httpErr(w, 403, transferForbidden)
			return
		}
		var ack protocol.SecretTransferAck
		if err := decodeLimited(w, r, transferMaxBody, &ack); err != nil {
			httpErr(w, 400, "invalid request body")
			return
		}
		status := protocol.SecretTransferDelivered
		if !ack.OK {
			status = protocol.SecretTransferRejected
		}
		s.finishTransfer(w, t, status, protocol.SecretTransferSent)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) hCancelSecretTransfer(w http.ResponseWriter, r *http.Request) {
	t, role, ok := s.transferFor(w, r)
	if !ok {
		return
	}
	if !role.dst {
		httpErr(w, 403, transferForbidden)
		return
	}
	s.finishTransfer(w, t, protocol.SecretTransferCancelled, protocol.SecretTransferPending, protocol.SecretTransferSent)
}

func (s *Server) setTransferPayload(w http.ResponseWriter, r *http.Request, t protocol.SecretTransfer) {
	var p protocol.SecretTransferPayload
	limit := int64(base64.StdEncoding.EncodedLen(transferMaxPayload)) + 1024
	if err := decodeLimited(w, r, limit, &p); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			httpErr(w, http.StatusRequestEntityTooLarge, "payload too large")
			return
		}
		httpErr(w, 400, "invalid request body")
		return
	}
	ct, err := base64.StdEncoding.DecodeString(p.Ciphertext)
	if err != nil || len(ct) == 0 {
		httpErr(w, 400, "ciphertext must be base64")
		return
	}
	if len(ct) > transferMaxPayload {
		httpErr(w, http.StatusRequestEntityTooLarge, "payload too large")
		return
	}
	if err := s.store.SetSecretTransferPayload(t.ID, p.Ciphertext); err != nil {
		s.transferErr(w, err)
		return
	}
	t.Status = protocol.SecretTransferSent
	s.logTransfer("secret transfer sent", t)
	writeJSON(w, map[string]string{"status": t.Status})
}

func (s *Server) finishTransfer(w http.ResponseWriter, t protocol.SecretTransfer, status string, from ...string) {
	if err := s.store.FinishSecretTransfer(t.ID, status, from...); err != nil {
		s.transferErr(w, err)
		return
	}
	t.Status = status
	s.logTransfer("secret transfer "+status, t)
	writeJSON(w, map[string]string{"status": status})
}

func (s *Server) transferErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrConflict):
		httpErr(w, 409, "the secret transfer is no longer in a state that allows this")
	case errors.Is(err, store.ErrNotFound):
		httpErr(w, 404, "secret transfer not found")
	default:
		s.log.Error("secret transfer", "err", err)
		httpErr(w, 500, "internal error")
	}
}

func (s *Server) hSecretTransfers(w http.ResponseWriter, r *http.Request) {
	ts, err := s.store.SecretTransfers()
	if err != nil {
		s.log.Error("list secret transfers", "err", err)
		httpErr(w, 500, "internal error")
		return
	}
	out := make([]protocol.SecretTransfer, len(ts))
	for i, t := range ts {
		out[i] = publicTransfer(t)
	}
	writeJSON(w, out)
}

func (s *Server) hAdminCancelSecretTransfer(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.SecretTransfer(r.PathValue("id"))
	if err != nil {
		s.transferErr(w, err)
		return
	}
	if t.Final() {
		httpErr(w, 409, "secret transfer already "+t.Status)
		return
	}
	s.finishTransfer(w, t, protocol.SecretTransferCancelled, protocol.SecretTransferPending, protocol.SecretTransferSent)
}

func (s *Server) gcSecretTransfers(time.Time) {
	if n, err := s.store.ExpireSecretTransfers(); err != nil {
		s.log.Error("expire secret transfers", "err", err)
	} else if n > 0 {
		s.log.Info("secret transfers expired", "n", n)
	}
	if _, err := s.store.PruneSecretTransfers(transferRetention); err != nil {
		s.log.Error("prune secret transfers", "err", err)
	}
}

func decodeLimited(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v)
}
