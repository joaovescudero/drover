package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
	"github.com/joaovescudero/drover/internal/textutil"
)

const (
	pairCodeAlphabet  = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	pairCodeLen       = 8
	pairDefaultTTL    = 10 * time.Minute
	pairMinTTL        = time.Minute
	pairMaxTTL        = time.Hour
	pairRetention     = 24 * time.Hour
	pairRateLimit     = 10
	pairRateWindow    = time.Minute
	pairInvalidMsg    = "invalid or expired pairing code"
	pairedTokenBytes  = 24
	pairRedeemMaxBody = 1 << 14
)

var reservedWorkerIDs = []string{"pair", "pairings", "revoke", "update"}

type pairedTokens struct {
	mu     sync.RWMutex
	byHash map[string]string
	ids    map[string]bool
}

func (p *pairedTokens) set(hashes map[string]string, ids []store.PairedWorker, skip func(string) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.byHash = map[string]string{}
	p.ids = map[string]bool{}
	for h, id := range hashes {
		if !skip(id) {
			p.byHash[h] = id
		}
	}
	for _, w := range ids {
		p.ids[w.ID] = true
	}
}

func (p *pairedTokens) add(hash, id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byHash == nil {
		p.byHash, p.ids = map[string]string{}, map[string]bool{}
	}
	for h, wid := range p.byHash {
		if wid == id {
			delete(p.byHash, h)
		}
	}
	p.byHash[hash] = id
	p.ids[id] = true
}

func (p *pairedTokens) revoke(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for h, wid := range p.byHash {
		if wid == id {
			delete(p.byHash, h)
		}
	}
}

func (p *pairedTokens) lookup(tok string) string {
	if tok == "" {
		return ""
	}
	h := []byte(hashHex(tok))
	p.mu.RLock()
	defer p.mu.RUnlock()
	var id string
	for hash, wid := range p.byHash {
		if subtle.ConstantTimeCompare(h, []byte(hash)) == 1 {
			id = wid
		}
	}
	return id
}

func (p *pairedTokens) known(id string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.ids[id]
}

type rateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	hits   map[string][]time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{limit: limit, window: window, hits: map[string][]time.Time{}}
}

func (l *rateLimiter) allow(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := now.Add(-l.window)
	hs := l.hits[key]
	i := 0
	for i < len(hs) && !hs[i].After(cut) {
		i++
	}
	hs = hs[i:]
	if len(hs) >= l.limit {
		l.hits[key] = hs
		return false, hs[0].Add(l.window).Sub(now)
	}
	l.hits[key] = append(hs, now)
	return true, 0
}

func (l *rateLimiter) prune(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := now.Add(-l.window)
	for k, hs := range l.hits {
		if len(hs) == 0 || !hs[len(hs)-1].After(cut) {
			delete(l.hits, k)
		}
	}
}

func hashHex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func newPairingCode() (string, error) {
	b := make([]byte, pairCodeLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	out := make([]byte, pairCodeLen)
	for i, v := range b {
		out[i] = pairCodeAlphabet[int(v)%len(pairCodeAlphabet)]
	}
	return string(out), nil
}

func displayCode(code string) string {
	if len(code) != pairCodeLen {
		return code
	}
	return code[:4] + "-" + code[4:]
}

func normalizeCode(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '-', ' ', '\t', '\n', '\r':
			return -1
		case 'O':
			return '0'
		case 'I', 'L':
			return '1'
		}
		return r
	}, strings.ToUpper(s))
}

func newWorkerToken() (string, error) {
	b := make([]byte, pairedTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (s *Server) configWorker(id string) bool {
	_, ok := s.cfg.Workers[id]
	return ok
}

func (s *Server) knownWorker(id string) bool {
	return s.configWorker(id) || s.paired.known(id)
}

func (s *Server) loadPairedTokens() error {
	hashes, err := s.store.PairedTokens()
	if err != nil {
		return err
	}
	ids, err := s.store.PairedWorkers()
	if err != nil {
		return err
	}
	s.paired.set(hashes, ids, func(id string) bool {
		if s.configWorker(id) {
			s.log.Warn("worker is in server.yaml and paired; server.yaml wins and the paired token is ignored", "worker", id)
			return true
		}
		return false
	})
	return nil
}

func validPairingWorkerID(id string) error {
	if !config.ValidID(id) {
		return fmt.Errorf("invalid worker_id %q: lowercase letters, digits, - and _ (max 41 chars)", id)
	}
	if slices.Contains(reservedWorkerIDs, id) {
		return fmt.Errorf("worker_id %q is reserved", id)
	}
	return nil
}

func pairingTTL(raw string) (time.Duration, error) {
	if raw == "" {
		return pairDefaultTTL, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < pairMinTTL || d > pairMaxTTL {
		return 0, fmt.Errorf("ttl must be a duration between %s and %s", pairMinTTL, pairMaxTTL)
	}
	return d, nil
}

func (s *Server) hCreatePairing(w http.ResponseWriter, r *http.Request) {
	var req protocol.PairingRequest
	if err := decode(r, &req); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if err := validPairingWorkerID(req.WorkerID); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	ttl, err := pairingTTL(req.TTL)
	if err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	projects := textutil.NonNil(slices.Compact(slices.Sorted(slices.Values(req.Projects))))
	s.mu.RLock()
	for _, p := range projects {
		if _, ok := s.projects[p]; !ok {
			s.mu.RUnlock()
			httpErr(w, 400, fmt.Sprintf("unknown project %q", p))
			return
		}
	}
	s.mu.RUnlock()
	if s.configWorker(req.WorkerID) {
		httpErr(w, 409, "worker "+req.WorkerID+" is in server.yaml")
		return
	}
	expires := s.opts.now().Add(ttl)
	for range 3 {
		code, err := newPairingCode()
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		info, err := s.store.CreatePairing(store.NewPairing{CodeHash: hashHex(code), WorkerID: req.WorkerID, Projects: projects, ExpiresAt: expires})
		if errors.Is(err, store.ErrCodeInUse) {
			continue
		}
		if errors.Is(err, store.ErrConflict) {
			httpErr(w, 409, "worker "+req.WorkerID+" is already paired or has a pending pairing")
			return
		}
		if err != nil {
			httpErr(w, 500, err.Error())
			return
		}
		s.log.Info("worker pairing created", "pairing", info.ID, "worker", info.WorkerID, "projects", info.Projects, "expires_at", info.ExpiresAt)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(protocol.PairingResponse{ID: info.ID, Code: displayCode(code), WorkerID: info.WorkerID,
			Projects: info.Projects, ExpiresAt: info.ExpiresAt})
		return
	}
	httpErr(w, 500, "could not generate a unique pairing code")
}

func (s *Server) hPairings(w http.ResponseWriter, r *http.Request) {
	ps, err := s.store.Pairings()
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	writeJSON(w, ps)
}

func (s *Server) hWorkerDelete(w http.ResponseWriter, r *http.Request) {
	a, b := r.PathValue("a"), r.PathValue("b")
	switch {
	case a == "pairings":
		s.cancelPairing(w, b)
	case b == "token":
		s.revokeWorkerToken(w, a)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) cancelPairing(w http.ResponseWriter, id string) {
	err := s.store.CancelPairing(id)
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "no pending pairing "+id)
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	s.log.Info("worker pairing cancelled", "pairing", id)
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) revokeWorkerToken(w http.ResponseWriter, id string) {
	if s.configWorker(id) {
		httpErr(w, 409, "worker "+id+" is in server.yaml; remove it there")
		return
	}
	err := s.store.RevokeWorkerToken(id)
	if errors.Is(err, store.ErrNotFound) {
		httpErr(w, 404, "no active paired worker "+id)
		return
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	s.paired.revoke(id)
	s.log.Info("paired worker token revoked", "worker", id)
	writeJSON(w, map[string]bool{"ok": true})
}

func clientIP(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

func (s *Server) hPair(w http.ResponseWriter, r *http.Request) {
	if ok, wait := s.pairLimit.allow(clientIP(r), s.opts.now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(max(wait, time.Second).Seconds()))))
		httpErr(w, http.StatusTooManyRequests, "too many pairing attempts; try again later")
		return
	}
	var req protocol.PairRedeemRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, pairRedeemMaxBody)).Decode(&req); err != nil {
		httpErr(w, 400, pairInvalidMsg)
		return
	}
	tok, err := newWorkerToken()
	if err != nil {
		httpErr(w, 500, "internal error")
		return
	}
	tokHash := hashHex(tok)
	info, err := s.store.RedeemPairing(hashHex(normalizeCode(req.Code)),
		store.PairRedeem{Hostname: textutil.Truncate(req.Hostname, 255), OS: textutil.Truncate(req.OS, 32), Arch: textutil.Truncate(req.Arch, 32), TokenHash: tokHash},
		s.configWorker)
	if errors.Is(err, store.ErrInvalidPairing) {
		s.log.Warn("worker pairing redeem rejected", "remote", clientIP(r))
		httpErr(w, 400, pairInvalidMsg)
		return
	}
	if err != nil {
		s.log.Error("worker pairing redeem", "err", err)
		httpErr(w, 500, "internal error")
		return
	}
	s.paired.add(tokHash, info.WorkerID)
	s.log.Info("worker paired", "pairing", info.ID, "worker", info.WorkerID, "hostname", req.Hostname, "os", req.OS, "arch", req.Arch)
	for _, p := range info.Projects {
		s.addPairedHost(p, info.WorkerID)
	}
	writeJSON(w, protocol.PairRedeemResponse{WorkerID: info.WorkerID, Token: tok, Projects: info.Projects})
}

func (s *Server) addPairedHost(project, worker string) {
	s.mu.RLock()
	ent, ok := s.projects[project]
	s.mu.RUnlock()
	if !ok {
		s.log.Warn("paired worker: project no longer exists; hosts not updated", "project", project, "worker", worker)
		return
	}
	fail := func(err error) {
		s.log.Error("paired worker: could not add the worker to the project's hosts", "project", project, "worker", worker, "err", err)
		s.report(errorReport{Kind: reportProcess, Project: project, Op: "pair_hosts",
			Message: fmt.Sprintf("worker %s was paired but could not be added to the project's hosts (fix it in the project settings): %v", worker, err)})
	}
	if ent.base == nil {
		fail(errors.New("project config is invalid on disk"))
		return
	}
	ps, err := s.store.ProjectSettings(project)
	if err != nil {
		fail(err)
		return
	}
	hosts := ent.base.Project.Hosts
	if ps.Hosts != nil {
		hosts = *ps.Hosts
	}
	if len(hosts) == 0 || slices.Contains(hosts, config.AnyHost) || slices.Contains(hosts, worker) {
		return
	}
	next := slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(hosts), worker))))
	ps.Hosts = &next
	if _, _, err := s.applyProjectSettings(project, ps); err != nil {
		fail(err)
		return
	}
	s.log.Info("paired worker added to project hosts", "project", project, "worker", worker)
}

func (s *Server) gcPairings(now time.Time) {
	if n, err := s.store.ExpirePairings(); err != nil {
		s.log.Error("expire pairings", "err", err)
	} else if n > 0 {
		s.log.Info("worker pairings expired", "n", n)
	}
	if _, err := s.store.PrunePairings(pairRetention); err != nil {
		s.log.Error("prune pairings", "err", err)
	}
	s.pairLimit.prune(now)
}
