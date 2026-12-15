package engine

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

// With a check: run installs only when the check fails, before the first step.
func TestHostSetupInstallsWhenCheckFails(t *testing.T) {
	e, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	dir := t.TempDir()
	tool, count := filepath.Join(dir, "tool"), filepath.Join(dir, "count")
	e.Project.HostSetup = []config.HostSetup{{
		Name: "tool-" + t.Name(), Check: "test -x " + tool,
		Run: "echo x >> " + count + " && printf '#!/bin/sh\\n' > " + tool + " && chmod +x " + tool,
	}}
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.snapshot(), "\n"))
	}
	ev := strings.Join(rep.snapshot(), "\n")
	if !strings.Contains(ev, ": installing") || !strings.Contains(ev, ": ok") {
		t.Fatalf("events:\n%s", ev)
	}

	// A second run on the same host finds it installed and does not run again.
	e2, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	e2.Project.HostSetup = e.Project.HostSetup
	if status, err := e2.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("second: status=%s err=%v", status, err)
	}
	if b, _ := os.ReadFile(count); strings.Count(string(b), "x") != 1 {
		t.Fatalf("run executed %d times, want 1", strings.Count(string(b), "x"))
	}
}

// Without a check: run once per host, again only when the entry changes.
func TestHostSetupWithoutCheckRunsOncePerContent(t *testing.T) {
	count := filepath.Join(t.TempDir(), "count")
	exec := func(run string) {
		t.Helper()
		e, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
		e.Layout.Root = filepath.Join(filepath.Dir(count), "root") // same host data across runs
		e.Project.HostSetup = []config.HostSetup{{Name: "once-" + t.Name(), Run: run}}
		if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
			t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.snapshot(), "\n"))
		}
	}
	exec("echo a >> " + count)
	exec("echo a >> " + count)
	exec("echo b >> " + count) // edited entry: runs again
	if b, _ := os.ReadFile(count); string(b) != "a\nb\n" {
		t.Fatalf("runs = %q", b)
	}
}

// A failing install (or a check still failing after it) fails the run as
// host environment, before any step, without routing to fix steps.
func TestHostSetupFailureIsEnvironment(t *testing.T) {
	for _, c := range []struct{ check, run, want string }{
		{"", "echo no network; exit 7", "run failed (exit 7): no network"},
		{"echo missing; exit 1", "true", "check still failing after run (exit 1): missing"},
	} {
		e, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
		e.Project.HostSetup = []config.HostSetup{{Name: "bad-" + t.Name(), Check: c.check, Run: c.run}}
		status, err := e.Execute(context.Background())
		if status != protocol.StatusFailed || err == nil || !isEnvFailure(err) || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("status=%s err=%v, want %q", status, err, c.want)
		}
		if e.State.Vars["verified"] != nil || e.State.Visits["fix"] != 0 {
			t.Fatal("no step may run after a failed host_setup")
		}
		if e.State.Cursor != "verify" {
			t.Fatalf("cursor = %q, want the first step (retry resumes there)", e.State.Cursor)
		}
	}
}

// os/hosts scope the entry like health checks.
func TestHostSetupSkipsOtherHosts(t *testing.T) {
	e, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	other := "linux"
	if runtime.GOOS == "linux" {
		other = "darwin"
	}
	e.Project.HostSetup = []config.HostSetup{
		{Name: "os-" + t.Name(), Run: "exit 1", OS: []string{other}},
		{Name: "host-" + t.Name(), Run: "exit 1", Hosts: []string{"some-other-worker"}},
	}
	if status, err := e.Execute(context.Background()); err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v", status, err)
	}
}
