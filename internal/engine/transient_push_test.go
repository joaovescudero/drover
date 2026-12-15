package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/protocol"
)

// The git/curl network errors of run 261211-f11a9137a3d7 are transient;
// credential errors and server refusals are not.
func TestIsTransientGitNetwork(t *testing.T) {
	for _, m := range []string{
		"git push -u origin HEAD:refs/heads/x: exit status 1: pre-push: lint\nerror: RPC failed; curl 56 Recv failure: Connection reset by peer\nsend-pack: unexpected disconnect while reading sideband packet\nfatal: the remote end hung up unexpectedly\nEverything up-to-date",
		"git push origin x: exit status 1: send-pack: unexpected disconnect while reading sideband packet",
		"git ls-remote --exit-code --heads origin refs/heads/x: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': Recv failure: Connection reset by peer",
		"git ls-remote --exit-code --heads origin refs/heads/x: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': Connection timed out after 300007 milliseconds",
		"git fetch origin: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': Could not resolve host: github.com",
		"git fetch origin: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 503",
		"git fetch origin: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': Failed to connect to github.com port 443 after 129 ms: Couldn't connect to server",
		"git fetch origin: exit status 128: fetch-pack: unexpected disconnect\nfatal: early EOF",
		"git fetch: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': gnutls_handshake() failed: Error in the pull function.",
		"git fetch: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': OpenSSL SSL_read: SSL_ERROR_SYSCALL, errno 104",
		"git fetch: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': OpenSSL SSL_connect: SSL_ERROR_SYSCALL in connection to github.com:443",
		`Get "https://api.github.com/x": dial tcp: lookup api.github.com: no such host`,
		"HTTP 503: unavailable",
	} {
		if !isTransient(fmt.Errorf("%s", m)) {
			t.Errorf("not transient: %s", m)
		}
	}
	for _, m := range []string{
		"git push: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403",
		"git push: exit status 128: remote: Invalid username or token.\nfatal: Authentication failed for 'https://github.com/o/r.git/'",
		"git fetch: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 404",
		"git push: exit status 1: ! [rejected]        HEAD -> x (non-fast-forward)",
		"git push: exit status 1: remote: error: GH006\n! [remote rejected] HEAD -> x (pre-receive hook declined)",
		"git push: exit status 1: ! [remote rejected] HEAD -> x (" + refusal + ")",
		"git fetch: exit status 128: fatal: unable to access 'https://github.com/o/r.git/': SSL certificate problem: unable to get local issuer certificate",
		"HTTP 405: merge conflict",
	} {
		if isTransient(fmt.Errorf("%s", m)) {
			t.Errorf("transient: %s", m)
		}
	}
	if isTransient(failf("RPC failed; curl 56 Recv failure")) {
		t.Error("a stepFailure is never transient")
	}
}

// netFailFlow pushes with a pre-push hook that prints curl's network error
// for the first `fails` attempts; on_failure would send it to an agent.
const netFailFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: hook
    type: shell
    with: {run: "cp {{.Vars.hook}} .git/hooks/pre-push && chmod +x .git/hooks/pre-push && echo x > feature.txt"}
  - {id: push, type: git.commit_push, with: {require_changes: true}, on_failure: fix}
  - {id: done, type: set, with: {vars: {r: ok}}, next: end}
  - id: fix
    type: agent
    with: {prompt: "fix the push"}
    max_visits: 3
    next: push
`

func netFailSetup(t *testing.T, fails int, wf string) (*Engine, *memReporter, *int, func() int) {
	t.Helper()
	old := retryBackoff
	retryBackoff = time.Millisecond
	t.Cleanup(func() { retryBackoff = old })
	dir := t.TempDir()
	count := filepath.Join(dir, "attempts")
	hook := filepath.Join(dir, "pre-push")
	script := fmt.Sprintf(`#!/bin/sh
echo x >> %q
n=$(wc -l < %q)
if [ "$n" -le %d ]; then
  echo "error: RPC failed; curl 56 Recv failure: Connection reset by peer" >&2
  echo "send-pack: unexpected disconnect while reading sideband packet" >&2
  echo "fatal: the remote end hung up unexpectedly" >&2
  exit 1
fi
`, count, count, fails)
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	agentCalls := 0
	ag := &fakeAgent{act: func(dir, p string) string { agentCalls++; return "" }}
	e, rep, _ := setup(t, wf, nil, &fakeVCS{origin: newOrigin(t)}, ag)
	e.State.Vars["hook"] = hook
	return e, rep, &agentCalls, func() int {
		b, _ := os.ReadFile(count)
		return strings.Count(string(b), "x")
	}
}

// A push that keeps failing on the network is retried, then fails the run as
// an environment failure resumable at the push step, never running the
// on_failure agent nor spending its visits.
func TestPushNetworkFailureIsEnvFailure(t *testing.T) {
	e, rep, agentCalls, attempts := netFailSetup(t, 100, netFailFlow)
	status, err := e.Execute(context.Background())
	log := strings.Join(rep.snapshot(), "\n")
	if status != protocol.StatusFailed {
		t.Fatalf("status=%s err=%v\n%s", status, err, log)
	}
	if !isEnvFailure(err) || !IsStepFailure(err) {
		t.Errorf("err not an env failure: %v", err)
	}
	if !strings.Contains(err.Error(), "network/remote server") || !strings.Contains(err.Error(), "RPC failed") {
		t.Errorf("err = %v", err)
	}
	if e.State.Cursor != "push" {
		t.Errorf("cursor = %q, want push", e.State.Cursor)
	}
	if *agentCalls != 0 || e.State.Visits["fix"] != 0 {
		t.Errorf("on_failure ran: agent calls %d, fix visits %d", *agentCalls, e.State.Visits["fix"])
	}
	if n := attempts(); n != transientRetries+1 {
		t.Errorf("push attempts = %d, want %d", n, transientRetries+1)
	}
}

// A push whose network recovers within the retries continues normally.
func TestPushNetworkRecovers(t *testing.T) {
	e, rep, agentCalls, attempts := netFailSetup(t, 2, netFailFlow)
	status, err := e.Execute(context.Background())
	if status != protocol.StatusSucceeded || e.State.Vars["r"] != "ok" {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.snapshot(), "\n"))
	}
	if *agentCalls != 0 || attempts() != 3 {
		t.Errorf("agent calls %d, push attempts %d", *agentCalls, attempts())
	}
}

// Best-effort steps keep being skipped when they fail on the network: the
// environment failure only replaces failures that would have failed the run
// or routed to on_failure.
func TestTransientBestEffortStepsContinue(t *testing.T) {
	for name, opt := range map[string]string{
		"continue_on_error": "continue_on_error: true",
		"on_failure end":    "on_failure: end",
	} {
		t.Run(name, func(t *testing.T) {
			wf := strings.Replace(netFailFlow, "on_failure: fix}", opt+"}", 1)
			e, rep, agentCalls, attempts := netFailSetup(t, 100, wf)
			status, err := e.Execute(context.Background())
			log := strings.Join(rep.snapshot(), "\n")
			if status != protocol.StatusSucceeded || err != nil {
				t.Fatalf("status=%s err=%v\n%s", status, err, log)
			}
			if *agentCalls != 0 {
				t.Errorf("fix agent ran %d times", *agentCalls)
			}
			if n := attempts(); n != transientRetries+1 {
				t.Errorf("push attempts = %d, want %d (still retried)", n, transientRetries+1)
			}
			if opt == "continue_on_error: true" && e.State.Vars["r"] != "ok" {
				t.Errorf("did not move on to the next step: r=%v\n%s", e.State.Vars["r"], log)
			}
		})
	}
}
