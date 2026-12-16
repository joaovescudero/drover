package engine

import (
	"cmp"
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
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
)

func envf(format string, a ...any) error {
	return &stepFailure{err: fmt.Errorf(format, a...), env: true}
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
	var checks []config.HealthCheck
	for _, h := range e.Bundle.Project.Health {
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
		if err := sleepCtx(ctx, min(healthLockPoll, left)); err != nil {
			return err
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
		return envf("host environment %q still failing after %s (check: %v): %s", h.Name, wait, lastErr, textutil.Tail(lastOut, 500))
	}
	lockErr := func(err error) error {
		if errors.Is(err, ErrCancelled) {
			return ErrCancelled
		}
		e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("health %s: timed out waiting for steps in use", h.Name))
		return stillFailing()
	}
	for attempt := 0; ; attempt++ {
		if err := acquireHealthLock(ctx, deadline, m.TryRLock); err != nil {
			return lockErr(err)
		}
		out, err := e.hostCmd(ctx, h.Check, healthTimeout(h))
		if err == nil {
			if attempt > 0 {
				e.Reporter.Event(stepID, protocol.EventInfo, "health "+h.Name+": ok")
			}
			return nil
		}
		m.RUnlock()
		if ctx.Err() != nil {
			return ErrCancelled
		}
		lastErr, lastOut = err, out
		e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("health %s failing: %v\n%s", h.Name, err, textutil.Tail(out, 1500)))
		if h.Repair != "" && repairs < healthMaxRepairs {
			if err := acquireHealthLock(ctx, deadline, m.TryLock); err != nil {
				return lockErr(err)
			}
			if _, cerr := e.hostCmd(ctx, h.Check, healthTimeout(h)); cerr != nil && ctx.Err() == nil {
				repairs++
				e.Reporter.Event(stepID, protocol.EventInfo, fmt.Sprintf("health %s: repairing (attempt %d)", h.Name, repairs))
				rout, rerr := e.hostCmd(ctx, h.Repair, healthTimeout(h))
				if rerr != nil {
					e.Reporter.Event(stepID, protocol.EventWarn, fmt.Sprintf("health %s: repair failed: %v\n%s", h.Name, rerr, textutil.Tail(rout, 1500)))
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
		if err := sleepCtx(ctx, healthRecheck); err != nil {
			return err
		}
	}
}

func healthTimeout(h config.HealthCheck) time.Duration {
	return cmp.Or(h.Timeout.D(), 5*time.Minute)
}

func (e *Engine) hostCmd(ctx context.Context, script string, timeout time.Duration) (string, error) {
	out, err := e.sh(ctx, e.Layout.Root, script, nil, timeout)
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		err = fmt.Errorf("exit %d", ee.ExitCode())
	}
	return out, err
}
