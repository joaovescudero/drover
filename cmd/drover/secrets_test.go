package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/server"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type secretsEnv struct {
	root  string
	url   string
	admin *client.Client
	yaml  map[string]string
	data  map[string]string
}

func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func newSecretsEnv(t *testing.T) *secretsEnv {
	t.Helper()
	root := t.TempDir()
	for id, hosts := range map[string]string{"acme": "[w1, w2]", "solo": "[w1]"} {
		dir := filepath.Join(root, "projects", id)
		writeTestFile(t, filepath.Join(dir, "project.yaml"), "id: "+id+"\nhosts: "+hosts+"\ntracker: {type: none}\nrepos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]\n", 0o600)
		writeTestFile(t, filepath.Join(dir, "workflow.yaml"), "steps:\n  - {id: gate, type: approval}\n", 0o600)
	}
	t.Setenv("T_SEC_ADMIN", strings.Repeat("a", 20))
	t.Setenv("T_SEC_W1", strings.Repeat("1", 20))
	t.Setenv("T_SEC_W2", strings.Repeat("2", 20))
	s, err := server.New(&server.Config{DataDir: filepath.Join(root, "server"), ProjectsDir: filepath.Join(root, "projects"), AdminToken: "osenv:T_SEC_ADMIN",
		Workers: map[string]string{"w1": "osenv:T_SEC_W1", "w2": "osenv:T_SEC_W2"}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	e := &secretsEnv{root: root, url: ts.URL, admin: client.New(ts.URL, strings.Repeat("a", 20)), yaml: map[string]string{}, data: map[string]string{}}
	for _, w := range []string{"w1", "w2"} {
		e.data[w] = filepath.Join(root, w, "data")
		e.yaml[w] = filepath.Join(root, w, "worker.yaml")
		writeTestFile(t, e.yaml[w], "server: "+ts.URL+"\ntoken: "+strings.Repeat(w[1:], 20)+"\nname: "+w+"\ndata_dir: "+e.data[w]+"\n", 0o600)
	}
	return e
}

func (e *secretsEnv) envFile(w, project string) string { return secrets.File(e.data[w], project) }

type pendingRequest struct {
	out    *lockedBuffer
	done   chan error
	cancel context.CancelFunc
}

var transferLine = regexp.MustCompile(`transfer ([0-9a-f]+): .*\nfingerprint: ([0-9A-Z-]+)`)

func (p *pendingRequest) idAndFingerprint(t *testing.T) (string, string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m := transferLine.FindStringSubmatch(p.out.String()); m != nil {
			return m[1], m[2]
		}
		select {
		case err := <-p.done:
			t.Fatalf("request ended early: %v\n%s", err, p.out.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("no transfer id in:\n%s", p.out.String())
	return "", ""
}

func (p *pendingRequest) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-p.done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("request did not finish")
	}
	return nil
}

func (e *secretsEnv) request(t *testing.T, w string, args ...string) *pendingRequest {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p := &pendingRequest{out: &lockedBuffer{}, done: make(chan error, 1), cancel: cancel}
	go func() {
		p.done <- secretsCmd(ctx, append(append([]string{"request"}, args...), "-c", e.yaml[w]), secretsIO{out: p.out, poll: 10 * time.Millisecond})
	}()
	return p
}

func (e *secretsEnv) send(w, id, answer string, tty bool, extra ...string) (string, error) {
	var out bytes.Buffer
	err := secretsCmd(context.Background(), append([]string{"send", id, "-c", e.yaml[w]}, extra...), secretsIO{in: strings.NewReader(answer), out: &out, tty: tty})
	return out.String(), err
}

func (e *secretsEnv) status(t *testing.T, id string) string {
	t.Helper()
	ts, err := e.admin.SecretTransfers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range ts {
		if x.ID == id {
			return x.Status
		}
	}
	return ""
}

func TestSecretsRequestSendE2E(t *testing.T) {
	e := newSecretsEnv(t)
	marker := filepath.Join(e.root, "EXECUTED")
	src := "# acme\r\nexport GITHUB_TOKEN=ghp_source\r\nJIRA_TOKEN=\"jira source\"\r\nHOOK=!touch " + marker + "\r\nno newline at end"
	writeTestFile(t, e.envFile("w1", "acme"), src, 0o600)

	req := e.request(t, "w2", "acme", "--from", "w1/acme")
	id, fp := req.idAndFingerprint(t)
	if !regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{4}-[0-9A-HJKMNP-TV-Z]{4}-[0-9A-HJKMNP-TV-Z]{4}$`).MatchString(fp) {
		t.Fatalf("fingerprint %q", fp)
	}
	var pend bytes.Buffer
	if err := secretsCmd(context.Background(), []string{"pending", "-c", e.yaml["w1"]}, secretsIO{out: &pend}); err != nil ||
		!strings.Contains(pend.String(), id) || !strings.Contains(pend.String(), "w2/acme") || !strings.Contains(pend.String(), "all") {
		t.Fatalf("pending: %v\n%s", err, pend.String())
	}
	out, err := e.send("w1", id, "y\n", true)
	if err != nil || !strings.Contains(out, "fingerprint: "+fp) || !strings.Contains(out, "Send? [y/N]") {
		t.Fatalf("send: %v\n%s", err, out)
	}
	if err := req.wait(t); err != nil {
		t.Fatalf("request: %v\n%s", err, req.out.String())
	}
	got, err := os.ReadFile(e.envFile("w2", "acme"))
	if err != nil || string(got) != src {
		t.Fatalf("destination %q %v", got, err)
	}
	if st, _ := os.Stat(e.envFile("w2", "acme")); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", st.Mode().Perm())
	}
	if e.status(t, id) != protocol.SecretTransferDelivered {
		t.Fatalf("status %s", e.status(t, id))
	}

	before, _ := e.admin.SecretTransfers(context.Background())
	err = secretsCmd(context.Background(), []string{"request", "acme", "--from", "w1/acme", "-c", e.yaml["w2"]}, secretsIO{out: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("existing file without flag: %v", err)
	}
	err = secretsCmd(context.Background(), []string{"request", "acme", "--from", "w1/acme", "--force", "--merge", "-c", e.yaml["w2"]}, secretsIO{out: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("--force --merge: %v", err)
	}
	if after, _ := e.admin.SecretTransfers(context.Background()); len(after) != len(before) {
		t.Fatal("a request was created despite the local error")
	}

	writeTestFile(t, e.envFile("w2", "acme"), "# dst\nGITHUB_TOKEN=old\nLOCAL=keep\n", 0o600)
	writeTestFile(t, e.envFile("w1", "acme"), "GITHUB_TOKEN=new\nJIRA_TOKEN=j\nOTHER=o\n", 0o600)
	req = e.request(t, "w2", "acme", "--from", "w1/acme", "--only", "JIRA_TOKEN,GITHUB_TOKEN", "--merge")
	id, _ = req.idAndFingerprint(t)
	if _, err := e.send("w1", id, "", false, "--yes"); err != nil {
		t.Fatal(err)
	}
	if err := req.wait(t); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(e.envFile("w2", "acme")); string(got) != "# dst\nGITHUB_TOKEN=new\nLOCAL=keep\nJIRA_TOKEN=j\n" {
		t.Fatalf("merge: %q", got)
	}

	req = e.request(t, "w2", "acme", "--from", "w1/acme", "--force")
	id, _ = req.idAndFingerprint(t)
	if _, err := e.send("w1", id, "", false, "--yes"); err != nil {
		t.Fatal(err)
	}
	if err := req.wait(t); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(e.envFile("w2", "acme")); string(got) != "GITHUB_TOKEN=new\nJIRA_TOKEN=j\nOTHER=o\n" {
		t.Fatalf("force: %q", got)
	}

	req = e.request(t, "w1", "solo", "--from", "w1/acme", "--only", "OTHER")
	id, _ = req.idAndFingerprint(t)
	if _, err := e.send("w1", id, "yes\n", true); err != nil {
		t.Fatal(err)
	}
	if err := req.wait(t); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(e.envFile("w1", "solo")); string(got) != "OTHER=o\n" {
		t.Fatalf("same host: %q", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("!cmd was executed")
	}
}

func TestSecretsSendRefusals(t *testing.T) {
	e := newSecretsEnv(t)
	writeTestFile(t, e.envFile("w1", "acme"), "A=1\nB=2\n", 0o600)

	req := e.request(t, "w2", "acme", "--from", "w1/acme", "--only", "A,K2,K3")
	id, _ := req.idAndFingerprint(t)
	if _, err := e.send("w1", id, "", false); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("no tty: %v", err)
	}
	if _, err := e.send("w1", id, "", false, "--yes"); err == nil || err.Error() != "missing keys in acme.env: K2, K3" {
		t.Fatalf("missing keys: %v", err)
	}
	if e.status(t, id) != protocol.SecretTransferPending {
		t.Fatal("status changed by a local error")
	}
	req.cancel()
	if err := req.wait(t); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted request: %v", err)
	}
	if e.status(t, id) != protocol.SecretTransferCancelled {
		t.Fatalf("interrupt did not cancel: %s", e.status(t, id))
	}
	if _, err := os.Stat(e.envFile("w2", "acme")); err == nil {
		t.Fatal("destination written")
	}

	req = e.request(t, "w2", "acme", "--from", "w1/acme")
	id, _ = req.idAndFingerprint(t)
	out, err := e.send("w1", id, "n\n", true)
	if err != nil || !strings.Contains(out, "rejected") {
		t.Fatalf("answer no: %v %s", err, out)
	}
	if err := req.wait(t); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("request after reject: %v", err)
	}
	if _, err := os.Stat(e.envFile("w2", "acme")); err == nil {
		t.Fatal("destination written after reject")
	}

	os.Remove(e.envFile("w1", "acme"))
	req = e.request(t, "w2", "acme", "--from", "w1/acme")
	id, _ = req.idAndFingerprint(t)
	if _, err := e.send("w1", id, "", false, "--yes"); err == nil {
		t.Fatal("missing source file accepted")
	}
	if e.status(t, id) != protocol.SecretTransferPending {
		t.Fatal("missing file changed the status")
	}
	req.cancel()
	req.wait(t)

	for _, args := range [][]string{{}, {"bogus"}, {"request", "acme"}, {"request", "acme", "--from", "w1"}, {"send"}} {
		if err := secretsCmd(context.Background(), args, secretsIO{out: io.Discard}); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}
