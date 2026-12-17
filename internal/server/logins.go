package server

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/store"
)

const (
	loginRetention  = 24 * time.Hour
	loginMaxBody    = 1 << 13
	loginMaxCode    = 512
	loginMaxURL     = 2048
	loginMaxMessage = 512
	loginForbidden  = "forbidden"
)

func (s *Server) logLogin(msg string, l protocol.RemoteLogin) {
	s.log.Info(msg, "login", l.ID, "worker", l.Worker, "project", l.Project, "mode", l.Mode, "status", l.Status)
}

func (s *Server) loginErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrConflict):
		httpErr(w, 409, "the remote login is no longer in a state that allows this")
	case errors.Is(err, store.ErrNotFound):
		httpErr(w, 404, "remote login not found")
	default:
		s.log.Error("remote login", "err", err)
		httpErr(w, 500, "internal error")
	}
}

func (s *Server) hCreateLogin(w http.ResponseWriter, r *http.Request) {
	worker, project := r.PathValue("id"), r.PathValue("project")
	var req protocol.LoginStart
	if err := decodeOptional(r, &req); err != nil {
		httpErr(w, 400, "invalid request body")
		return
	}
	if !s.activeWorker(worker) {
		httpErr(w, 404, "unknown worker "+worker)
		return
	}
	b, ok := s.bundle(project)
	if !ok {
		httpErr(w, 404, "unknown project "+project)
		return
	}
	if b.Project.AI.Provider != config.ProviderClaudeCode {
		httpErr(w, 400, "project "+project+" uses ai.provider "+b.Project.AI.Provider+": remote login needs "+config.ProviderClaudeCode)
		return
	}
	if req.Mode == "" {
		req.Mode = protocol.LoginModeSetupToken
	}
	if req.Mode != protocol.LoginModeSetupToken && req.Mode != protocol.LoginModeLogin {
		httpErr(w, 400, "mode must be setup_token or login")
		return
	}
	if !s.assignedTo(worker, project) {
		httpErr(w, 403, "worker "+worker+" is not assigned to project "+project)
		return
	}
	l, err := s.store.CreateLogin(worker, project, req.Mode)
	var active *store.ActiveLoginError
	if errors.As(err, &active) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		writeJSON(w, map[string]string{"error": "a remote login is already active for this worker and project", "login_id": active.ID})
		return
	}
	if err != nil {
		s.log.Error("create remote login", "err", err)
		httpErr(w, 500, "internal error")
		return
	}
	s.logLogin("remote login requested", l)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	writeJSON(w, protocol.LoginCreated{LoginID: l.ID, Status: l.Status, ExpiresAt: l.ExpiresAt})
}

func (s *Server) hGetLogin(w http.ResponseWriter, r *http.Request) {
	l, err := s.store.Login(r.PathValue("id"))
	if err != nil {
		s.loginErr(w, err)
		return
	}
	writeJSON(w, l)
}

func (s *Server) hLogins(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ls, err := s.store.Logins(q.Get("worker"), q.Get("project"))
	if err != nil {
		s.loginErr(w, err)
		return
	}
	writeJSON(w, ls)
}

func validLoginCode(code string) bool {
	if code == "" || len(code) > loginMaxCode || !utf8.ValidString(code) {
		return false
	}
	for _, c := range code {
		if unicode.IsControl(c) || c == '\u2028' || c == '\u2029' {
			return false
		}
	}
	return true
}

func (s *Server) hLoginCode(w http.ResponseWriter, r *http.Request) {
	var req protocol.LoginCode
	if err := decodeLimited(w, r, loginMaxBody, &req); err != nil {
		httpErr(w, 400, "invalid request body")
		return
	}
	code := strings.TrimSpace(req.Code)
	if !validLoginCode(code) {
		httpErr(w, 400, "code must be 1-512 bytes on one line, without control characters")
		return
	}
	l, err := s.store.Login(r.PathValue("id"))
	if err != nil {
		s.loginErr(w, err)
		return
	}
	if l.Status != protocol.LoginAwaitingCode {
		httpErr(w, 409, "remote login is "+l.Status+", not awaiting_code")
		return
	}
	if err := s.store.SetLoginCode(l.ID, code); err != nil {
		s.loginErr(w, err)
		return
	}
	s.logLogin("remote login code received", l)
	writeJSON(w, map[string]string{"status": l.Status})
}

func (s *Server) hCancelLogin(w http.ResponseWriter, r *http.Request) {
	l, err := s.store.Login(r.PathValue("id"))
	if err != nil {
		s.loginErr(w, err)
		return
	}
	if l.Final() {
		httpErr(w, 409, "remote login already "+l.Status)
		return
	}
	if err := s.store.CancelLogin(l.ID); err != nil {
		s.loginErr(w, err)
		return
	}
	l.Status = protocol.LoginCancelled
	s.logLogin("remote login cancelled", l)
	writeJSON(w, map[string]string{"status": l.Status})
}

func (s *Server) workerLogin(w http.ResponseWriter, r *http.Request) (protocol.RemoteLogin, bool) {
	me := workerID(r)
	l, err := s.store.Login(r.PathValue("id"))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Error("load remote login", "err", err)
		httpErr(w, 500, "internal error")
		return l, false
	}
	if err != nil || l.Worker != me || !s.assignedTo(me, l.Project) {
		httpErr(w, 403, loginForbidden)
		return l, false
	}
	return l, true
}

func validLoginURL(raw string) bool {
	if len(raw) > loginMaxURL || strings.ContainsFunc(raw, unicode.IsControl) || strings.ContainsAny(raw, " \t") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != ""
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (s *Server) hWorkerLoginAction(w http.ResponseWriter, r *http.Request) {
	l, ok := s.workerLogin(w, r)
	if !ok {
		return
	}
	switch r.PathValue("action") {
	case "start":
		if err := s.store.ClaimLogin(l.ID); err != nil {
			s.loginErr(w, err)
			return
		}
		l.Status = protocol.LoginStarting
	case "url":
		var req protocol.LoginURL
		if err := decodeLimited(w, r, loginMaxBody, &req); err != nil {
			httpErr(w, 400, "invalid request body")
			return
		}
		if !validLoginURL(req.URL) {
			httpErr(w, 400, "url must be https and at most 2048 bytes")
			return
		}
		if err := s.store.SetLoginURL(l.ID, req.URL); err != nil {
			s.loginErr(w, err)
			return
		}
		l.Status = protocol.LoginAwaitingCode
	case "result":
		var req protocol.LoginResult
		if err := decodeLimited(w, r, loginMaxBody, &req); err != nil {
			httpErr(w, 400, "invalid request body")
			return
		}
		if req.OK {
			req.Error = ""
		} else if req.Error == "" {
			req.Error = "login failed"
		}
		if err := s.store.FinishLogin(l.ID, req.OK, clip(req.Error, loginMaxMessage), clip(req.Warning, loginMaxMessage)); err != nil {
			s.loginErr(w, err)
			return
		}
		l.Status = protocol.LoginFailed
		if req.OK {
			l.Status = protocol.LoginSucceeded
		}
	default:
		http.NotFound(w, r)
		return
	}
	s.logLogin("remote login "+l.Status, l)
	writeJSON(w, map[string]string{"status": l.Status})
}

func (s *Server) hWorkerLoginPoll(w http.ResponseWriter, r *http.Request) {
	l, ok := s.workerLogin(w, r)
	if !ok {
		return
	}
	sig, unsub := s.hub.Subscribe()
	defer unsub()
	deadline := time.NewTimer(s.opts.leaseWait)
	defer deadline.Stop()
	for {
		got, code, err := s.store.TakeLoginCode(l.ID)
		if err != nil {
			s.loginErr(w, err)
			return
		}
		if code != "" {
			s.logLogin("remote login code delivered", got)
			writeJSON(w, protocol.LoginPoll{Status: got.Status, Code: code})
			return
		}
		if got.Final() {
			writeJSON(w, protocol.LoginPoll{Status: got.Status})
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.stopping:
			writeJSON(w, protocol.LoginPoll{Status: got.Status})
			return
		case <-deadline.C:
			writeJSON(w, protocol.LoginPoll{Status: got.Status})
			return
		case <-sig:
		}
	}
}

func (s *Server) heartbeatLogins(id string, resp *protocol.HeartbeatResponse) {
	ls, err := s.store.PendingLogins(id)
	if err != nil {
		s.log.Warn("heartbeat: pending remote logins", "worker", id, "err", err)
		return
	}
	for _, l := range ls {
		if s.assignedTo(id, l.Project) {
			resp.Logins = append(resp.Logins, protocol.LoginJob{ID: l.ID, Project: l.Project, Mode: l.Mode})
		}
	}
}

func (s *Server) gcLogins(time.Time) {
	if n, err := s.store.ExpireLogins(); err != nil {
		s.log.Error("expire remote logins", "err", err)
	} else if n > 0 {
		s.log.Info("remote logins expired", "n", n)
	}
	if _, err := s.store.DeleteOldLogins(loginRetention); err != nil {
		s.log.Error("prune remote logins", "err", err)
	}
}
