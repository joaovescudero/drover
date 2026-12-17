package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/model"
)

const healthFlow = `
steps:
  - id: verify
    type: set
    with: {vars: {verified: yes}}
    on_failure: fix
  - {id: fix, type: set, with: {vars: {fixed: yes}}}
`

func TestHealthRepairsBeforeStep(t *testing.T) {
	e, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	flag := filepath.Join(t.TempDir(), "net-ok")
	e.Bundle.Project.Health = []config.HealthCheck{{
		Name: "net-" + t.Name(), Check: "test -f " + flag, Repair: "touch " + flag, Steps: []string{"verify"},
	}}
	status, err := e.Execute(context.Background())
	if err != nil || status != model.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.snapshot(), "\n"))
	}
	if _, err := os.Stat(flag); err != nil {
		t.Fatal("repair did not run")
	}
}

func TestHealthStaysBrokenFailsWithoutFixStep(t *testing.T) {
	old := healthRecheck
	healthRecheck = 10 * time.Millisecond
	defer func() { healthRecheck = old }()
	e, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	e.Bundle.Project.Health = []config.HealthCheck{{
		Name: "net-" + t.Name(), Check: "echo vm unreachable; exit 1", Repair: "true",
		Steps: []string{"verify"}, Wait: config.Duration(50 * time.Millisecond),
	}}
	status, err := e.Execute(context.Background())
	if status != model.StatusFailed || err == nil || !isEnvFailure(err) {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if !strings.Contains(err.Error(), "vm unreachable") {
		t.Fatalf("err = %v", err)
	}
	if e.State.Vars["fixed"] != nil || e.State.Visits["fix"] != 0 {
		t.Fatal("fix step must not run for environment failures")
	}
	if !IsStepFailure(err) {
		t.Fatal("environment failures must not be reported as drover bugs")
	}
}

func TestHealthRepairWaitsForStepsInUse(t *testing.T) {
	e, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	flag := filepath.Join(t.TempDir(), "ok")
	name := "net-" + t.Name()
	e.Bundle.Project.Health = []config.HealthCheck{{Name: name, Check: "test -f " + flag, Repair: "touch " + flag, Steps: []string{"verify"}}}

	m := healthLock(name)
	m.RLock()
	done := make(chan struct{})
	go func() {
		e.Execute(context.Background())
		close(done)
	}()
	waitForEvent(t, rep, "health "+name+" failing", 10*time.Second)
	if _, err := os.Stat(flag); err == nil {
		t.Fatal("repair ran while another run held the check")
	}
	select {
	case <-done:
		t.Fatal("run finished while another run held the check")
	default:
	}
	m.RUnlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not finish after the lock was released")
	}
	if e.State.Vars["verified"] != "yes" {
		t.Fatalf("run did not pass the check after the repair: %v", e.State.Vars)
	}
}

func waitForEvent(t *testing.T, rep *memReporter, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !strings.Contains(strings.Join(rep.snapshot(), "\n"), substr) {
		if time.Now().After(deadline) {
			t.Fatalf("no event containing %q after %s:\n%s", substr, timeout, strings.Join(rep.snapshot(), "\n"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func runHealthBlocked(t *testing.T, ctx context.Context, wait time.Duration) (e *Engine, rep *memReporter, flag string, name string, done chan error) {
	t.Helper()
	e, rep, _ = setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	flag = filepath.Join(t.TempDir(), "repaired")
	name = "net-" + t.Name()
	e.Bundle.Project.Health = []config.HealthCheck{{
		Name: name, Check: "echo vm unreachable; exit 1", Repair: "touch " + flag,
		Steps: []string{"verify"}, Wait: config.Duration(wait),
	}}
	m := healthLock(name)
	m.RLock()
	t.Cleanup(m.RUnlock)
	done = make(chan error, 1)
	go func() {
		status, err := e.Execute(ctx)
		if err == nil && status != model.StatusFailed {
			err = fmt.Errorf("status = %s", status)
		} else if err != nil && status != model.StatusFailed && !errors.Is(err, ErrCancelled) {
			err = fmt.Errorf("status = %s: %v", status, err)
		}
		done <- err
	}()
	return e, rep, flag, name, done
}

func TestHealthRepairWaitRespectsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, rep, flag, name, done := runHealthBlocked(t, ctx, time.Hour)
	waitForEvent(t, rep, "health "+name+" failing", 10*time.Second)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrCancelled) {
			t.Fatalf("err = %v, want ErrCancelled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("run did not stop after cancel while waiting for the repair lock")
	}
	if _, err := os.Stat(flag); err == nil {
		t.Fatal("repair ran while another run held the check")
	}
}

func TestHealthRepairWaitHonoursWait(t *testing.T) {
	start := time.Now()
	e, _, flag, _, done := runHealthBlocked(t, context.Background(), 200*time.Millisecond)
	select {
	case err := <-done:
		if err == nil || !isEnvFailure(err) || !IsStepFailure(err) {
			t.Fatalf("err = %v, want environment failure", err)
		}
		if !strings.Contains(err.Error(), "still failing after 200ms") || !strings.Contains(err.Error(), "vm unreachable") {
			t.Fatalf("err = %v", err)
		}
		if d := time.Since(start); d < 200*time.Millisecond {
			t.Fatalf("failed before wait ran out: %s", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run kept waiting for the repair lock past its wait")
	}
	if e.State.Vars["fixed"] != nil || e.State.Visits["fix"] != 0 {
		t.Fatal("fix step must not run for environment failures")
	}
	if _, err := os.Stat(flag); err == nil {
		t.Fatal("repair ran while another run held the check")
	}
}

func TestHealthWaitingRepairDoesNotBlockReaders(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	_, firstRep, _, name, done := runHealthBlocked(t, ctx, time.Hour)
	defer func() { cancel(); <-done }()
	waitForEvent(t, firstRep, "health "+name+" failing", 10*time.Second)
	other, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	other.Bundle.Project.Health = []config.HealthCheck{{Name: name, Check: "true", Steps: []string{"verify"}}}
	res := make(chan error, 1)
	go func() {
		status, err := other.Execute(context.Background())
		if err == nil && status != model.StatusSucceeded {
			err = fmt.Errorf("status = %s", status)
		}
		res <- err
	}()
	select {
	case err := <-res:
		if err != nil {
			t.Fatalf("other run: %v\n%s", err, strings.Join(rep.snapshot(), "\n"))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a waiting repair blocked another run from taking the check")
	}
}

func TestHealthReadWaitRespectsCancelAndWait(t *testing.T) {
	name := "net-" + t.Name()
	m := healthLock(name)
	m.Lock()
	defer m.Unlock()
	run := func(ctx context.Context, wait time.Duration) chan error {
		e, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
		e.Bundle.Project.Health = []config.HealthCheck{{Name: name, Check: "true", Steps: []string{"verify"}, Wait: config.Duration(wait)}}
		errc := make(chan error, 1)
		go func() { _, err := e.Execute(ctx); errc <- err }()
		return errc
	}

	ctx, cancel := context.WithCancel(context.Background())
	errc := run(ctx, 0)
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, ErrCancelled) {
			t.Fatalf("err = %v, want ErrCancelled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("wait for the repair ignored cancel")
	}

	errc = run(context.Background(), 100*time.Millisecond)
	select {
	case err := <-errc:
		if !isEnvFailure(err) || !strings.Contains(err.Error(), "waiting for health lock") {
			t.Fatalf("err = %v, want environment failure", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait for the repair ignored the check's wait")
	}
}

func TestHealthConfigValidation(t *testing.T) {
	all := map[string]string{
		"project.yaml": `
id: demo
tracker: {type: none}
repos: [{name: app, type: github, owner: o, repo: r, token: secret:T}]
health: [{name: x, check: "true"}]
`,
		"workflow.yaml": "steps: [{id: a, type: set}]",
	}
	if _, err := config.BundleFromFiles(all); err == nil || !strings.Contains(err.Error(), "steps are required") {
		t.Fatalf("err = %v", err)
	}
}

func TestHealthSkippedOutsideOSAndHosts(t *testing.T) {
	for name, h := range map[string]config.HealthCheck{
		"os":    {OS: []string{"plan9"}},
		"hosts": {Hosts: []string{"some-mac"}},
	} {
		t.Run(name, func(t *testing.T) {
			e, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
			e.Worker = "linux-box"
			h.Name, h.Check, h.Repair, h.Steps = "net-"+t.Name(), "exit 1", "exit 127", []string{"verify"}
			e.Bundle.Project.Health = []config.HealthCheck{h}
			status, err := e.Execute(context.Background())
			if err != nil || status != model.StatusSucceeded || e.State.Vars["verified"] != "yes" {
				t.Fatalf("status=%s err=%v vars=%v", status, err, e.State.Vars)
			}
		})
	}
}

func TestHealthCheckAppliesTo(t *testing.T) {
	h := config.HealthCheck{OS: []string{"darwin"}, Hosts: []string{"mac", "mac-2"}}
	for _, c := range []struct {
		worker, goos string
		want         bool
	}{{"mac", "darwin", true}, {"mac", "linux", false}, {"linux-1", "darwin", false}} {
		if got := h.AppliesTo(c.worker, c.goos); got != c.want {
			t.Errorf("AppliesTo(%q, %q) = %v", c.worker, c.goos, got)
		}
	}
	if !(config.HealthCheck{}).AppliesTo("x", "linux") {
		t.Error("unscoped check must apply everywhere")
	}
}

func TestHealthSharedNamesInOppositeOrderDoNotDeadlock(t *testing.T) {
	old := healthRecheck
	healthRecheck = 10 * time.Millisecond
	defer func() { healthRecheck = old }()
	dir := t.TempDir()
	a, b := "a-"+t.Name(), "b-"+t.Name()
	rendezvous := func(me, other string) string {
		return "touch " + filepath.Join(dir, me) + "; for i in $(seq 100); do test -f " +
			filepath.Join(dir, other) + " && break; sleep 0.01; done; true"
	}
	flag := func(n string) config.HealthCheck {
		f := filepath.Join(dir, n)
		return config.HealthCheck{Check: "test -f " + f, Repair: "touch " + f, Steps: []string{"verify"}}
	}

	eA, repA, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	hb := flag("fb")
	hb.Name = b
	eA.Bundle.Project.Health = []config.HealthCheck{
		{Name: a, Check: rendezvous("readyA", "readyB"), Steps: []string{"verify"}},
		hb,
	}
	eB, repB, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	ha := flag("fa")
	ha.Name = a
	eB.Bundle.Project.Health = []config.HealthCheck{
		{Name: b, Check: rendezvous("readyB", "readyA"), Steps: []string{"verify"}},
		ha,
	}

	type result struct {
		status string
		err    error
	}
	resA, resB := make(chan result, 1), make(chan result, 1)
	go func() { s, err := eA.Execute(context.Background()); resA <- result{s, err} }()
	go func() { s, err := eB.Execute(context.Background()); resB <- result{s, err} }()
	timeout := time.After(10 * time.Second)
	var got [2]result
	for i, ch := range []chan result{resA, resB} {
		select {
		case got[i] = <-ch:
		case <-timeout:
			t.Fatalf("runs deadlocked\nA:\n%s\nB:\n%s",
				strings.Join(repA.snapshot(), "\n"), strings.Join(repB.snapshot(), "\n"))
		}
	}
	for i, e := range []*Engine{eA, eB} {
		if got[i].err != nil || got[i].status != model.StatusSucceeded || e.State.Vars["verified"] != "yes" {
			t.Fatalf("run %d: status=%s err=%v vars=%v", i, got[i].status, got[i].err, e.State.Vars)
		}
	}
}
