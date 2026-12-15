package worker

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/workspace"
)

// TestMain doubles as a tiny HTTP app for the app tests: when
// AUTOPILOT_TEST_APP is set the test binary serves on that address.
func TestMain(m *testing.M) {
	if addr := os.Getenv("AUTOPILOT_TEST_APP"); addr != "" {
		http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
		os.Stdout.WriteString("app listening on " + addr + "\n")
		http.ListenAndServe(addr, nil)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestParseFindings(t *testing.T) {
	ok := []string{
		`{"findings":[{"title":"A","briefing":"b","category":"bugs","priority":"high","fingerprint":"a"}],"summary":"fine"}`,
		"Here you go:\n```json\n{\"findings\": [{\"title\":\"A\",\"briefing\":\"b\"}]}\n```\n",
		`[{"title":"A","briefing":"b"}]`,
	}
	for _, s := range ok {
		f, _, err := ParseFindings(s)
		if err != nil || len(f) != 1 || f[0].Title != "A" {
			t.Errorf("%q: %+v %v", s, f, err)
		}
	}
	if f, sum, err := ParseFindings(`{"findings":[],"summary":"nothing"}`); err != nil || len(f) != 0 || sum != "nothing" {
		t.Errorf("empty: %+v %q %v", f, sum, err)
	}
	for _, s := range []string{"no json here", `{"findings": [ {"title": }`, `{"result":"x"}`, `{"findings":"nope"}`} {
		if _, _, err := ParseFindings(s); err == nil {
			t.Errorf("%q: expected error", s)
		}
	}
}

func TestTailLines(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 500; i++ {
		b.WriteString("line\n")
	}
	out := tailLines(b.String(), 200)
	if strings.Count(out, "line") != 200 || !strings.HasPrefix(out, "[… truncated]") {
		t.Fatalf("tail = %d lines", strings.Count(out, "line"))
	}
	if tailLines("a\nb\n", 200) != "a\nb" {
		t.Fatal("short output must be kept")
	}
	big := strings.Repeat("x", outputMaxSize*2)
	if len(tailLines(big, 10)) > outputMaxSize+20 {
		t.Fatal("byte cap not applied")
	}
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func testCycleEnv(t *testing.T, env map[string]string, secretVals map[string]string) *cycleEnv {
	t.Helper()
	dir := t.TempDir()
	p := &config.Project{ID: "p", Env: env}
	layout := workspace.NewLayout(dir, "p")
	if err := layout.Ensure(p); err != nil {
		t.Fatal(err)
	}
	sec := secrets.NewStatic("p", secretVals)
	e, err := workspace.NewEnv(p, layout, sec)
	if err != nil {
		t.Fatal(err)
	}
	return &cycleEnv{b: &config.Bundle{Project: *p}, sec: sec, layout: layout, env: e,
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestStartAppReadyE2EAndKill(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	ce := testCycleEnv(t, map[string]string{"AUTOPILOT_TEST_APP": addr, "APP_BIN": self}, map[string]string{"TOK": "supersecretvalue"})
	cfg := &config.AutopilotApp{
		// `sh -c` keeps a parent shell around the app: the whole group must die.
		Start:        `sh -c '"$APP_BIN"' & echo token supersecretvalue; wait`,
		Ready:        "http://" + addr + "/healthz",
		ReadyTimeout: config.Duration(20 * time.Second),
		URL:          "http://" + addr,
		E2E:          []string{`curl -fsS "$APP_URL/healthz" || wget -qO- "$APP_URL/healthz"`, "exit 3"},
	}
	info := &AppInfo{Enabled: true}
	stop := ce.startApp(context.Background(), t.TempDir(), cfg, info)
	if !info.Ready || info.Error != "" {
		stop()
		t.Fatalf("app not ready: %+v", info)
	}
	if len(info.E2E) != 2 || !info.E2E[0].OK || info.E2E[1].OK || info.E2E[1].ExitCode != 3 {
		stop()
		t.Fatalf("e2e = %+v", info.E2E)
	}
	stop()
	if strings.Contains(info.Log, "supersecretvalue") || !strings.Contains(info.Log, "***") {
		t.Errorf("app log not redacted: %q", info.Log)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			break // process group killed
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("app still listening after stop: process group not killed")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestStartAppNotReady(t *testing.T) {
	ce := testCycleEnv(t, nil, nil)
	cfg := &config.AutopilotApp{Start: "echo booting; exit 1", Ready: "true", ReadyTimeout: config.Duration(5 * time.Second)}
	info := &AppInfo{Enabled: true}
	stop := ce.startApp(context.Background(), t.TempDir(), cfg, info)
	defer stop()
	if info.Ready || !strings.Contains(info.Error, "exited") || !strings.Contains(info.Log, "booting") {
		t.Fatalf("info = %+v", info)
	}
	// ready command that never succeeds -> timeout error
	cfg = &config.AutopilotApp{Start: "sleep 30", Ready: "false", ReadyTimeout: config.Duration(1500 * time.Millisecond)}
	info = &AppInfo{Enabled: true}
	start := time.Now()
	stop2 := ce.startApp(context.Background(), t.TempDir(), cfg, info)
	stop2()
	if info.Ready || !strings.Contains(info.Error, "not ready") || time.Since(start) > 15*time.Second {
		t.Fatalf("info = %+v after %s", info, time.Since(start))
	}
}

func TestStartAppReadyURLAlreadyInUse(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		ce := testCycleEnv(t, nil, nil)
		dir := t.TempDir()
		cfg := &config.AutopilotApp{
			Start:        "touch started; sleep 5",
			Ready:        srv.URL + "/healthz",
			ReadyTimeout: config.Duration(5 * time.Second),
			URL:          srv.URL,
			E2E:          []string{"touch e2e-ran"},
		}
		info := &AppInfo{Enabled: true}
		start := time.Now()
		stop := ce.startApp(context.Background(), dir, cfg, info)
		elapsed := time.Since(start)
		stop()
		srv.Close()
		if info.Ready || !strings.Contains(info.Error, "already answers") || !strings.Contains(info.Error, srv.URL) || len(info.E2E) != 0 {
			t.Fatalf("status %d: info = %+v", status, info)
		}
		for _, f := range []string{"started", "e2e-ran"} {
			if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
				t.Errorf("status %d: %s exists: the app/e2e ran", status, f)
			}
		}
		if elapsed > 3*time.Second {
			t.Errorf("status %d: startApp took %s", status, elapsed)
		}
	}
}

func TestRunRedactsAndTruncates(t *testing.T) {
	ce := testCycleEnv(t, nil, map[string]string{"TOK": "supersecretvalue"})
	out := ce.run(context.Background(), t.TempDir(), "test", `for i in $(seq 1 300); do echo "line $i"; done; echo supersecretvalue; exit 2`, nil, time.Minute)
	if out.OK || out.ExitCode != 2 || strings.Contains(out.Output, "supersecretvalue") || strings.Contains(out.Output, "line 50\n") ||
		!strings.Contains(out.Output, "line 300") {
		t.Fatalf("out = %+v", out)
	}
}
