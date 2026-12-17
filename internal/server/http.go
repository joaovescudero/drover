package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/joaovescudero/drover/internal/store"
)

type ctxKey int

const workerKey ctxKey = 1

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	if s.cfg.WebDir != "" {
		mux.Handle("GET /", http.FileServer(http.Dir(s.cfg.WebDir)))
	} else {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			io.WriteString(w, "drover control plane: API only. Set web_dir in server.yaml to serve the web dashboard (github.com/joaovescudero/drover-ui).\n")
		})
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })

	mux.Handle("POST /api/worker/heartbeat", s.workerAuth(s.hHeartbeat))
	mux.Handle("GET /api/worker/bundle/{project}", s.workerAuth(s.hBundle))
	mux.Handle("POST /api/worker/intake", s.workerAuth(s.hIntake))
	mux.Handle("POST /api/worker/lease", s.workerAuth(s.hLease))
	mux.Handle("POST /api/worker/runs/{id}/update", s.workerAuth(s.hRunUpdate))
	mux.Handle("POST /api/worker/runs/{id}/events", s.workerAuth(s.hAddEvents))
	mux.Handle("POST /api/worker/runs/{id}/requeue-os", s.workerAuth(s.hRequeueOS))
	mux.Handle("GET /api/worker/runs/{id}/control", s.workerAuth(s.hControl))
	mux.Handle("GET /api/worker/ingest", s.workerAuth(s.hClaimIngest))
	mux.Handle("POST /api/worker/ingest/{id}/result", s.workerAuth(s.hIngestResult))
	mux.Handle("POST /api/worker/ingest/{id}/renew", s.workerAuth(s.hRenewIngest))
	mux.Handle("GET /api/worker/closes", s.workerAuth(s.hClaimCloses))
	mux.Handle("POST /api/worker/closes/{id}/result", s.workerAuth(s.hCloseResult))
	mux.Handle("GET /api/worker/attachments/{id}", s.workerAuth(s.hWorkerAttachment))
	mux.Handle("POST /api/worker/errors", s.workerAuth(s.hWorkerErrors))
	mux.Handle("POST /api/worker/autopilot/{project}/claim", s.workerAuth(s.hAutopilotClaim))
	mux.Handle("POST /api/worker/autopilot/{id}/result", s.workerAuth(s.hAutopilotResult))
	mux.Handle("POST /api/worker/queues/{id}/snapshot", s.workerAuth(s.hQueueSnapshot))
	mux.Handle("POST /api/worker/runs/{id}/queue", s.workerAuth(s.hQueuePropose))
	mux.Handle("GET /api/worker/binary/{os}/{arch}", s.workerAuth(s.hWorkerBinary))
	mux.Handle("POST /api/worker/secret-transfers", s.workerAuth(s.hCreateSecretTransfer))
	mux.Handle("GET /api/worker/secret-transfers", s.workerAuth(s.hPendingSecretTransfers))
	mux.Handle("GET /api/worker/secret-transfers/{id}", s.workerAuth(s.hGetSecretTransfer))
	mux.Handle("POST /api/worker/secret-transfers/{id}/{action}", s.workerAuth(s.hSecretTransferAction))
	mux.Handle("DELETE /api/worker/secret-transfers/{id}", s.workerAuth(s.hCancelSecretTransfer))
	mux.Handle("GET /api/worker/logins/{id}", s.workerAuth(s.hWorkerLoginPoll))
	mux.Handle("POST /api/worker/logins/{id}/{action}", s.workerAuth(s.hWorkerLoginAction))

	mux.Handle("GET /api/projects", s.adminAuth(s.hProjects))
	mux.Handle("GET /api/projects/source", s.adminAuth(s.hProjectsSource))
	mux.Handle("POST /api/projects/refresh", s.adminAuth(s.hProjectsRefresh))
	mux.Handle("PUT /api/projects/{id}/settings", s.adminAuth(s.hProjectSettings))
	mux.Handle("DELETE /api/projects/{id}/settings", s.adminAuth(s.hProjectSettings))
	mux.Handle("POST /api/projects/{id}/ping", s.adminAuth(s.hPing))
	mux.Handle("GET /api/workers", s.adminAuth(s.hWorkers))
	mux.Handle("POST /api/workers/pairings", s.adminAuth(s.hCreatePairing))
	mux.Handle("GET /api/workers/pairings", s.adminAuth(s.hPairings))
	mux.Handle("DELETE /api/workers/{a}/{b}", s.adminAuth(s.hWorkerDelete))
	mux.HandleFunc("POST /api/pair", s.hPair)
	mux.Handle("PUT /api/workers/{id}/settings", s.adminAuth(s.hWorkerSettings))
	mux.Handle("DELETE /api/workers/{id}/settings", s.adminAuth(s.hWorkerSettings))
	mux.Handle("POST /api/workers/{id}/update", s.adminAuth(s.hForceUpdate))
	mux.Handle("GET /api/secret-transfers", s.adminAuth(s.hSecretTransfers))
	mux.Handle("DELETE /api/secret-transfers/{id}", s.adminAuth(s.hAdminCancelSecretTransfer))
	mux.Handle("POST /api/workers/{id}/projects/{project}/login", s.adminAuth(s.hCreateLogin))
	mux.Handle("GET /api/logins", s.adminAuth(s.hLogins))
	mux.Handle("GET /api/logins/{id}", s.adminAuth(s.hGetLogin))
	mux.Handle("POST /api/logins/{id}/code", s.adminAuth(s.hLoginCode))
	mux.Handle("DELETE /api/logins/{id}", s.adminAuth(s.hCancelLogin))
	mux.Handle("GET /api/usage", s.adminAuth(s.hUsage))
	mux.Handle("GET /api/stream", s.adminAuth(s.hStream))
	mux.Handle("GET /api/runs", s.adminAuth(s.hListRuns))
	mux.Handle("POST /api/runs", s.adminAuth(s.hCreateRun))
	mux.Handle("GET /api/runs/{id}", s.adminAuth(s.hGetRun))
	mux.Handle("GET /api/runs/{id}/events", s.adminAuth(s.hEvents))
	mux.Handle("POST /api/runs/{id}/start", s.adminAuth(s.hStart))
	mux.Handle("POST /api/runs/{id}/cancel", s.adminAuth(s.hCancel))
	mux.Handle("POST /api/runs/{id}/retry", s.adminAuth(s.hRetry))
	mux.Handle("POST /api/runs/retry-failed", s.adminAuth(s.hRetryFailed))
	mux.Handle("POST /api/runs/{id}/close", s.adminAuth(s.hClose))
	mux.Handle("POST /api/runs/{id}/decision", s.adminAuth(s.hDecision))
	mux.Handle("POST /api/runs/{id}/repo", s.adminAuth(s.hSetRepo))
	mux.Handle("GET /api/ingest", s.adminAuth(s.hListIngest))
	mux.Handle("POST /api/ingest", s.adminAuth(s.hCreateIngest))
	mux.Handle("POST /api/ingest/{id}/retry", s.adminAuth(s.hRetryIngest))
	mux.Handle("POST /api/attachments", s.adminAuth(s.hUploadAttachment))
	mux.Handle("GET /api/attachments/{id}", s.adminAuth(s.hGetAttachment))
	mux.Handle("GET /api/autopilot", s.adminAuth(s.hAutopilotList))
	mux.Handle("POST /api/autopilot/{project}/{action}", s.adminAuth(s.hAutopilotAction))
	mux.Handle("PUT /api/autopilot/{project}/limits", s.adminAuth(s.hAutopilotLimits))
	mux.Handle("DELETE /api/autopilot/{project}/limits", s.adminAuth(s.hAutopilotLimits))
	mux.Handle("GET /api/queues", s.adminAuth(s.hListQueues))
	mux.Handle("POST /api/queues", s.adminAuth(s.hCreateQueue))
	mux.Handle("GET /api/queues/{id}", s.adminAuth(s.hGetQueue))
	mux.Handle("POST /api/queues/{id}/items/{key}/skip", s.adminAuth(s.hQueueSkip))
	mux.Handle("POST /api/queues/{id}/{action}", s.adminAuth(s.hQueueAction))
	mux.Handle("POST /api/devices", s.adminAuth(s.hRegisterDevice))
	mux.Handle("DELETE /api/devices/{token}", s.adminAuth(s.hDeleteDevice))
	return securityHeaders(mux)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		h.ServeHTTP(w, r)
	})
}

func bearer(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func (s *Server) adminAuth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(bearer(r)), []byte(s.admin)) != 1 {
			httpErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r)
	})
}

func (s *Server) workerAuth(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		var id string
		for t, wid := range s.workers {
			if subtle.ConstantTimeCompare([]byte(tok), []byte(t)) == 1 {
				id = wid
			}
		}
		if id == "" {
			id = s.paired.lookup(tok)
		}
		if id == "" {
			httpErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), workerKey, id)))
	})
}

func workerID(r *http.Request) string { return r.Context().Value(workerKey).(string) }

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func httpErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func decode(r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 32<<20)).Decode(v)
}

func decodeOptional(r *http.Request, v any) error {
	if err := decode(r, v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func statusErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		httpErr(w, 404, "run not found")
	case errors.Is(err, store.ErrActiveRun), errors.Is(err, store.ErrConflict):
		httpErr(w, 409, err.Error())
	default:
		httpErr(w, 500, err.Error())
	}
}

func (s *Server) Handler() http.Handler { return s.routes() }
