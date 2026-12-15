package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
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
	e.Project.Health = []config.HealthCheck{{
		Name: "net-" + t.Name(), Check: "test -f " + flag, Repair: "touch " + flag, Steps: []string{"verify"},
	}}
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.snapshot(), "\n"))
	}
	ev := strings.Join(rep.snapshot(), "\n")
	if !strings.Contains(ev, "repairing (attempt 1)") || !strings.Contains(ev, ": ok") {
		t.Fatalf("events:\n%s", ev)
	}
	if _, err := os.Stat(flag); err != nil {
		t.Fatal("repair did not run")
	}
}

// A check that stays broken fails the run as environment, never routing to
// the fix step (an agent cannot fix the host).
func TestHealthStaysBrokenFailsWithoutFixStep(t *testing.T) {
	old := healthRecheck
	healthRecheck = 10 * time.Millisecond
	defer func() { healthRecheck = old }()
	e, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	e.Project.Health = []config.HealthCheck{{
		Name: "net-" + t.Name(), Check: "echo vm unreachable; exit 1", Repair: "true",
		Steps: []string{"verify"}, Wait: config.Duration(50 * time.Millisecond),
	}}
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || err == nil || !isEnvFailure(err) {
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
	_ = rep
}

// A repair waits until no other run is inside a step that needs the check.
func TestHealthRepairWaitsForStepsInUse(t *testing.T) {
	e, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	flag := filepath.Join(t.TempDir(), "ok")
	name := "net-" + t.Name()
	e.Project.Health = []config.HealthCheck{{Name: name, Check: "test -f " + flag, Repair: "touch " + flag, Steps: []string{"verify"}}}

	m := healthLock(name)
	m.RLock() // another run is inside `verify`
	var done atomic.Bool
	go func() {
		e.Execute(context.Background())
		done.Store(true)
	}()
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(flag); err == nil || done.Load() {
		t.Fatal("repair ran while another run held the check")
	}
	m.RUnlock()
	for i := 0; i < 100 && !done.Load(); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if !done.Load() || e.State.Vars["verified"] != "yes" {
		t.Fatalf("run did not finish after the lock was released: %v", e.State.Vars)
	}
}

// runHealthBlocked starts a run whose check fails while another run is inside
// a step that holds the check, so it has to wait for the repair lock.
func runHealthBlocked(t *testing.T, ctx context.Context, wait time.Duration) (e *Engine, flag string, name string, done chan error) {
	t.Helper()
	e, _, _ = setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	flag = filepath.Join(t.TempDir(), "repaired")
	name = "net-" + t.Name()
	e.Project.Health = []config.HealthCheck{{
		Name: name, Check: "echo vm unreachable; exit 1", Repair: "touch " + flag,
		Steps: []string{"verify"}, Wait: config.Duration(wait),
	}}
	m := healthLock(name)
	m.RLock() // another run is inside `verify`
	t.Cleanup(m.RUnlock)
	done = make(chan error, 1)
	go func() {
		status, err := e.Execute(ctx)
		if err == nil && status != protocol.StatusFailed {
			err = fmt.Errorf("status = %s", status)
		} else if err != nil && status != protocol.StatusFailed && !errors.Is(err, ErrCancelled) {
			err = fmt.Errorf("status = %s: %v", status, err)
		}
		done <- err
	}()
	return e, flag, name, done
}

// Cancelling a run stops its wait for the repair lock right away.
func TestHealthRepairWaitRespectsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, flag, _, done := runHealthBlocked(t, ctx, time.Hour)
	time.Sleep(200 * time.Millisecond)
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

// The check's wait bounds the time spent waiting for the repair lock.
func TestHealthRepairWaitHonoursWait(t *testing.T) {
	start := time.Now()
	e, flag, _, done := runHealthBlocked(t, context.Background(), 200*time.Millisecond)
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

// A run waiting to repair does not stop other runs from taking the check.
func TestHealthWaitingRepairDoesNotBlockReaders(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	_, _, name, done := runHealthBlocked(t, ctx, time.Hour)
	defer func() { cancel(); <-done }()
	time.Sleep(200 * time.Millisecond) // run is now waiting to repair
	other, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	other.Project.Health = []config.HealthCheck{{Name: name, Check: "true", Steps: []string{"verify"}}}
	res := make(chan error, 1)
	go func() {
		status, err := other.Execute(context.Background())
		if err == nil && status != protocol.StatusSucceeded {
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

// Waiting for a repair in progress (another run holds the check) is
// cancellable and bounded by the check's wait.
func TestHealthReadWaitRespectsCancelAndWait(t *testing.T) {
	name := "net-" + t.Name()
	m := healthLock(name)
	m.Lock() // another run is repairing
	defer m.Unlock()
	run := func(ctx context.Context, wait time.Duration) chan error {
		e, _, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
		e.Project.Health = []config.HealthCheck{{Name: name, Check: "true", Steps: []string{"verify"}, Wait: config.Duration(wait)}}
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

// A check scoped to another OS or worker is skipped: the step runs without it.
func TestHealthSkippedOutsideOSAndHosts(t *testing.T) {
	for name, h := range map[string]config.HealthCheck{
		"os":    {OS: []string{"plan9"}},
		"hosts": {Hosts: []string{"some-mac"}},
	} {
		t.Run(name, func(t *testing.T) {
			e, rep, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
			e.Worker = "linux-box"
			h.Name, h.Check, h.Repair, h.Steps = "net-"+t.Name(), "exit 1", "exit 127", []string{"verify"}
			e.Project.Health = []config.HealthCheck{h}
			status, err := e.Execute(context.Background())
			if err != nil || status != protocol.StatusSucceeded {
				t.Fatalf("status=%s err=%v", status, err)
			}
			if ev := strings.Join(rep.snapshot(), "\n"); strings.Contains(ev, "health") {
				t.Fatalf("check ran:\n%s", ev)
			}
		})
	}
}

func TestHealthCheckAppliesTo(t *testing.T) {
	h := config.HealthCheck{OS: []string{"darwin"}, Hosts: []string{"mac", "mac-2"}}
	for _, c := range []struct {
		worker, goos string
		want         bool
	}{{"mac", "darwin", true}, {"mac", "linux", false}, {"ai-machine", "darwin", false}} {
		if got := h.AppliesTo(c.worker, c.goos); got != c.want {
			t.Errorf("AppliesTo(%q, %q) = %v", c.worker, c.goos, got)
		}
	}
	if !(config.HealthCheck{}).AppliesTo("x", "linux") {
		t.Error("unscoped check must apply everywhere")
	}
}

// Two projects that list the same check names in opposite order must not
// deadlock: locks are taken in name order whatever project.yaml says.
func TestHealthSharedNamesInOppositeOrderDoNotDeadlock(t *testing.T) {
	old := healthRecheck
	healthRecheck = 10 * time.Millisecond
	defer func() { healthRecheck = old }()
	dir := t.TempDir()
	a, b := "a-"+t.Name(), "b-"+t.Name()
	// rendezvous holds the first check's read lock until the other run holds
	// its own first one (or about 1s passes), then passes.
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
	eA.Project.Health = []config.HealthCheck{
		{Name: a, Check: rendezvous("readyA", "readyB"), Steps: []string{"verify"}},
		hb,
	}
	eB, repB, _ := setup(t, healthFlow, nil, &fakeVCS{origin: newOrigin(t)}, &fakeAgent{})
	ha := flag("fa")
	ha.Name = a
	eB.Project.Health = []config.HealthCheck{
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
		if got[i].err != nil || got[i].status != protocol.StatusSucceeded || e.State.Vars["verified"] != "yes" {
			t.Fatalf("run %d: status=%s err=%v vars=%v", i, got[i].status, got[i].err, e.State.Vars)
		}
	}
}
