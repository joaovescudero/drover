package engine

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
)

func TestHostSetupInstallsWhenCheckFails(t *testing.T) {
	e, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	dir := t.TempDir()
	tool, count := filepath.Join(dir, "tool"), filepath.Join(dir, "count")
	e.Bundle.Project.HostSetup = []config.HostSetup{{
		Name: "tool-" + t.Name(), Check: "test -x " + tool,
		Run: "echo x >> " + count + " && printf '#!/bin/sh\\n' > " + tool + " && chmod +x " + tool,
	}}
	status, err := e.Execute(context.Background())
	if err != nil || status != model.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.snapshot(), "\n"))
	}
	if _, err := os.Stat(tool); err != nil {
		t.Fatalf("not installed: %v", err)
	}

	e2, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	e2.Bundle.Project.HostSetup = e.Bundle.Project.HostSetup
	if status, err := e2.Execute(context.Background()); err != nil || status != model.StatusSucceeded {
		t.Fatalf("second: status=%s err=%v", status, err)
	}
	if b, _ := os.ReadFile(count); strings.Count(string(b), "x") != 1 {
		t.Fatalf("run executed %d times, want 1", strings.Count(string(b), "x"))
	}
}

func TestHostSetupWithoutCheckRunsOncePerContent(t *testing.T) {
	count := filepath.Join(t.TempDir(), "count")
	exec := func(run string) {
		t.Helper()
		e, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
		e.Layout.Root = filepath.Join(filepath.Dir(count), "root")
		if err := e.Layout.Ensure(&e.Bundle.Project); err != nil {
			t.Fatal(err)
		}
		e.Bundle.Project.HostSetup = []config.HostSetup{{Name: "once-" + t.Name(), Run: run}}
		if status, err := e.Execute(context.Background()); err != nil || status != model.StatusSucceeded {
			t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.snapshot(), "\n"))
		}
	}
	exec("echo a >> " + count)
	exec("echo a >> " + count)
	exec("echo b >> " + count)
	if b, _ := os.ReadFile(count); string(b) != "a\nb\n" {
		t.Fatalf("runs = %q", b)
	}
}

func TestHostSetupFailureIsEnvironment(t *testing.T) {
	for _, c := range []struct{ check, run, want string }{
		{"", "echo no network; exit 7", "run failed (exit 7): no network"},
		{"echo missing; exit 1", "true", "check still failing after run (exit 1): missing"},
	} {
		e, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
		e.Bundle.Project.HostSetup = []config.HostSetup{{Name: "bad-" + t.Name(), Check: c.check, Run: c.run}}
		status, err := e.Execute(context.Background())
		if status != model.StatusFailed || err == nil || !isEnvFailure(err) || !strings.Contains(err.Error(), c.want) {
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

func TestHostSetupSkipsOtherHosts(t *testing.T) {
	e, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	other := "linux"
	if runtime.GOOS == "linux" {
		other = "darwin"
	}
	e.Bundle.Project.HostSetup = []config.HostSetup{
		{Name: "os-" + t.Name(), Run: "exit 1", OS: []string{other}},
		{Name: "host-" + t.Name(), Run: "exit 1", Hosts: []string{"some-other-worker"}},
	}
	if status, err := e.Execute(context.Background()); err != nil || status != model.StatusSucceeded {
		t.Fatalf("status=%s err=%v", status, err)
	}
}
