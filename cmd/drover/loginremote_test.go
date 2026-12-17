package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
)

type fakeLoginServer struct {
	mu        sync.Mutex
	polls     int
	code      string
	cancelled bool
	final     protocol.RemoteLogin
	mode      string
}

func (f *fakeLoginServer) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == "POST" && r.URL.Path == "/api/workers/wk/projects/acme/login":
			var req protocol.LoginStart
			json.NewDecoder(r.Body).Decode(&req)
			f.mode = req.Mode
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(protocol.LoginCreated{LoginID: "L1", Status: protocol.LoginPending, ExpiresAt: time.Now().Add(10 * time.Minute)})
		case r.Method == "GET" && r.URL.Path == "/api/logins/L1":
			f.polls++
			l := protocol.RemoteLogin{ID: "L1", Worker: "wk", Project: "acme", Status: protocol.LoginPending}
			switch {
			case f.cancelled:
				l.Status = protocol.LoginCancelled
			case f.code != "" && f.final.Status != "":
				l = f.final
			case f.code != "":
				l.Status = protocol.LoginVerifying
			case f.polls > 1 && f.final.Status != "":
				l.Status, l.URL = protocol.LoginAwaitingCode, "https://claude.ai/oauth/authorize?x"
			}
			json.NewEncoder(w).Encode(l)
		case r.Method == "POST" && r.URL.Path == "/api/logins/L1/code":
			var req protocol.LoginCode
			json.NewDecoder(r.Body).Decode(&req)
			f.code = req.Code
			w.Write([]byte(`{"status":"awaiting_code"}`))
		case r.Method == "DELETE" && r.URL.Path == "/api/logins/L1":
			f.cancelled = true
			w.Write([]byte(`{"status":"cancelled"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	})
}

func runFakeLogin(t *testing.T, ctx context.Context, f *fakeLoginServer, mode, code string) (string, error) {
	t.Helper()
	ts := httptest.NewServer(f.handler(t))
	t.Cleanup(ts.Close)
	var out bytes.Buffer
	err := remoteLogin(ctx, client.New(ts.URL, "tok"), remoteLoginOpts{project: "acme", worker: "wk", mode: mode, out: &out,
		readCode: func() (string, error) { return code, nil }, every: 10 * time.Millisecond})
	return out.String(), err
}

func TestRemoteLoginCLI(t *testing.T) {
	f := &fakeLoginServer{final: protocol.RemoteLogin{ID: "L1", Status: protocol.LoginSucceeded, Warning: "set ai.oauth_token"}}
	out, err := runFakeLogin(t, context.Background(), f, protocol.LoginModeLogin, "  good#code\n")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{"waiting for worker wk", "https://claude.ai/oauth/authorize?x", "✓ logged in", "warning: set ai.oauth_token"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if f.code != "good#code" || f.mode != protocol.LoginModeLogin || strings.Contains(out, "good#code") {
		t.Fatalf("code %q mode %q\n%s", f.code, f.mode, out)
	}
}

func TestRemoteLoginCLIFailure(t *testing.T) {
	f := &fakeLoginServer{final: protocol.RemoteLogin{ID: "L1", Status: protocol.LoginFailed, Error: "authorization code rejected or expired"}}
	out, err := runFakeLogin(t, context.Background(), f, "", "bad#code")
	if err == nil || !strings.Contains(out, "✗ failed: authorization code rejected or expired") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestRemoteLoginCLIInterrupt(t *testing.T) {
	f := &fakeLoginServer{}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := runFakeLogin(t, ctx, f, "", "")
	if err == nil || !strings.Contains(err.Error(), "cancelled") || !f.cancelled {
		t.Fatalf("interrupt: %v cancelled=%v", err, f.cancelled)
	}
}

func TestLoginFlags(t *testing.T) {
	for _, c := range []struct {
		set    []string
		remote bool
		worker string
		want   string
	}{
		{nil, false, "", ""},
		{[]string{"c", "setup-token"}, false, "", ""},
		{[]string{"worker"}, false, "wk", "need --remote"},
		{[]string{"mode"}, false, "", "need --remote"},
		{[]string{"remote", "worker"}, true, "wk", ""},
		{[]string{"remote"}, true, "", "needs --worker"},
		{[]string{"remote", "worker", "c"}, true, "wk", "-c"},
		{[]string{"remote", "worker", "data-dir", "binary", "setup-token"}, true, "wk", "-data-dir, -binary, -setup-token"},
	} {
		set := map[string]bool{}
		for _, s := range c.set {
			set[s] = true
		}
		err := checkLoginFlags(set, c.remote, c.worker)
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%v remote=%v: %v, want %q", c.set, c.remote, err, c.want)
		}
	}
}
