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

func envf(format string, a ...any) error {
	return &stepFailure{msg: fmt.Sprintf(format, a...), env: true}
}

func isEnvFailure(err error) bool {
	var sf *stepFailure
	return errors.As(err, &sf) && sf.env
}

var healthLocks sync.Map

func healthLock(name string) *sync.RWMutex {
	m, _ := healthLocks.LoadOrStore(name, &sync.RWMutex{})
	return m.(*sync.RWMutex)
}

var healthRecheck = 30 * time.Second

const healthMaxRepairs = 3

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

var healthLockPoll = 50 * time.Millisecond

var errHealthLockTimeout = errors.New("timed out waiting for health lock")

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
