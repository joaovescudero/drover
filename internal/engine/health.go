package engine

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/config"
)

// envf is a failure of the host environment (a health check that stayed
// broken): the run fails without routing to fix steps.
func envf(format string, a ...any) error {
	return &stepFailure{msg: fmt.Sprintf(format, a...), env: true}
}

func isEnvFailure(err error) bool {
	var sf *stepFailure
	return errors.As(err, &sf) && sf.env
}

// healthLocks serialise repairs with the steps that need a check, per check
// name, across all runs of this worker process: steps hold the read side,
// a repair takes the write side so it never restarts something in use.
// Projects that use the same name share the lock.
//
// Lock order: within one guard, locks are always taken in ascending name
// order, across the whole process. A repair takes the write lock while the
// run still holds read locks on checks with lower names, so it only ever
// waits on a name above everything it holds; with one total order no wait
// cycle (deadlock) can form, whatever order project.yaml lists the checks in.
var healthLocks sync.Map // name -> *sync.RWMutex

func healthLock(name string) *sync.RWMutex {
	m, _ := healthLocks.LoadOrStore(name, &sync.RWMutex{})
	return m.(*sync.RWMutex)
}

// healthRecheck is the pause between attempts while a check keeps failing.
var healthRecheck = 30 * time.Second

const healthMaxRepairs = 3

// healthGuard makes sure every health check that lists step is passing and
// holds it (read lock) until release is called after the step.
func (e *Engine) healthGuard(ctx context.Context, step config.Step) (func(), error) {
	var held []*sync.RWMutex
	release := func() {
		for _, m := range held {
			m.RUnlock()
		}
	}
	if e.Project == nil {
		return release, nil
	}
	var checks []config.HealthCheck
	for _, h := range e.Project.Health {
		if slices.Contains(h.Steps, step.ID) && h.AppliesTo(e.Worker, runtime.GOOS) {
			checks = append(checks, h)
		}
	}
	// Ascending name order (see healthLocks); a copy, the config stays as is.
	slices.SortFunc(checks, func(x, y config.HealthCheck) int { return strings.Compare(x.Name, y.Name) })
	for _, h := range checks {
		m := healthLock(h.Name)
		if err := e.ensureHealthy(ctx, step.ID, h, m); err != nil {
			release()
			return nil, err
		}
		held = append(held, m)
	}
	return release, nil
}

// healthLockPoll is how often a run retries a busy health lock.
var healthLockPoll = 50 * time.Millisecond

var errHealthLockTimeout = errors.New("timed out waiting for health lock")

// acquireHealthLock calls try until it succeeds, ctx is done (ErrCancelled)
// or the deadline passes (errHealthLockTimeout). It polls TryLock/TryRLock
// instead of blocking so a wait can be cancelled and bounded, and so a run
// waiting to repair never registers as a pending writer: other runs can still
// take the read side meanwhile. The cost is that a steady stream of readers
// may starve a repair; that wait is bounded by the check's wait.
func acquireHealthLock(ctx context.Context, deadline time.Time, try func() bool) error {
	for !try() {
		if ctx.Err() != nil {
			return ErrCancelled
		}
		left := time.Until(deadline)
		if left <= 0 {
			return errHealthLockTimeout
		}
		t := time.NewTimer(min(healthLockPoll, left))
		select {
		case <-ctx.Done():
			t.Stop()
			return ErrCancelled
		case <-t.C:
		}
	}
	return nil
}

// ensureHealthy returns nil with m read-locked once h passes, repairing it
// (write-locked) when it fails, until h.Wait runs out. Waiting for either
// side of m counts against h.Wait and stops when ctx is cancelled.
func (e *Engine) ensureHealthy(ctx context.Context, stepID string, h config.HealthCheck, m *sync.RWMutex) error {
	wait := h.Wait.D()
	if wait == 0 {
		wait = 15 * time.Minute
	}
	deadline := time.Now().Add(wait)
	repairs := 0
	var lastErr error = errHealthLockTimeout
	lastOut := ""
	stillFailing := func() error {
		return envf("host environment %q still failing after %s (check: %v): %s", h.Name, wait, lastErr, tailStr(lastOut, 500))
	}
	lockErr := func(err error) error {
		if errors.Is(err, ErrCancelled) {
			return ErrCancelled
		}
		e.Reporter.Event(stepID, "warn", fmt.Sprintf("health %s: timed out waiting for steps in use", h.Name))
		return stillFailing()
	}
	for attempt := 0; ; attempt++ {
		if err := acquireHealthLock(ctx, deadline, m.TryRLock); err != nil {
			return lockErr(err)
		}
		out, err := e.healthCmd(ctx, h, h.Check)
		if err == nil {
			if attempt > 0 {
				e.Reporter.Event(stepID, "info", "health "+h.Name+": ok")
			}
			return nil
		}
		m.RUnlock()
		if ctx.Err() != nil {
			return ErrCancelled
		}
		lastErr, lastOut = err, out
		e.Reporter.Event(stepID, "warn", fmt.Sprintf("health %s failing: %v\n%s", h.Name, err, tailStr(out, 1500)))
		if h.Repair != "" && repairs < healthMaxRepairs {
			if err := acquireHealthLock(ctx, deadline, m.TryLock); err != nil {
				return lockErr(err)
			}
			// Another run may have repaired it while we waited for the lock.
			if _, cerr := e.healthCmd(ctx, h, h.Check); cerr != nil && ctx.Err() == nil {
				repairs++
				e.Reporter.Event(stepID, "info", fmt.Sprintf("health %s: repairing (attempt %d)", h.Name, repairs))
				rout, rerr := e.healthCmd(ctx, h, h.Repair)
				if rerr != nil {
					e.Reporter.Event(stepID, "warn", fmt.Sprintf("health %s: repair failed: %v\n%s", h.Name, rerr, tailStr(rout, 1500)))
				}
			}
			m.Unlock()
			if ctx.Err() != nil {
				return ErrCancelled
			}
			// Recheck right after a repair: repairs are capped and the read
			// lock wait above is bounded by the deadline, so this ends.
			continue
		}
		if time.Now().After(deadline) {
			return stillFailing()
		}
		select {
		case <-ctx.Done():
			return ErrCancelled
		case <-time.After(healthRecheck):
		}
	}
}

func (e *Engine) healthCmd(ctx context.Context, h config.HealthCheck, script string) (string, error) {
	timeout := h.Timeout.D()
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir := e.Layout.Root
	out, err := e.sh(cctx, dir, script, nil, timeout)
	if err == nil && cctx.Err() != nil {
		err = cctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		err = fmt.Errorf("exit %d", ee.ExitCode())
	}
	return out, err
}
