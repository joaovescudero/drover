package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/config"
)

// hostSetupLocks serialise each host_setup entry, by name, across all runs
// of this worker process: two runs starting together install once, the
// second one sees the check pass (or the marker) after waiting.
var hostSetupLocks sync.Map // name -> *sync.Mutex

func hostSetupLock(name string) *sync.Mutex {
	m, _ := hostSetupLocks.LoadOrStore(name, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// hostSetupWait bounds how long a run waits for another run's install of the
// same entry before failing as environment.
var hostSetupWait = 30 * time.Minute

// hostSetupMarker is where a check-less entry records that it ran on this
// host: keyed by the entry's content, so editing run makes it run again.
func (e *Engine) hostSetupMarker(h config.HostSetup) string {
	sum := sha256.Sum256([]byte(h.Name + "\x00" + h.Run))
	return filepath.Join(e.Layout.Root, "host_setup", h.Name+"-"+hex.EncodeToString(sum[:8])+".done")
}

// ensureHostSetup makes every host_setup entry that applies to this worker
// present, in project.yaml order, once per Execute (before its first step).
// A failure is a host environment failure: the run stops at stepID without
// routing to fix steps, and a retry starts again from there.
func (e *Engine) ensureHostSetup(ctx context.Context, stepID string) error {
	if e.hostSetupDone || e.Project == nil {
		return nil
	}
	for _, h := range e.Project.HostSetup {
		if !h.AppliesTo(e.Worker, runtime.GOOS) {
			continue
		}
		if err := e.hostSetupOne(ctx, stepID, h); err != nil {
			return err
		}
	}
	e.hostSetupDone = true
	return nil
}

func (e *Engine) hostSetupOne(ctx context.Context, stepID string, h config.HostSetup) error {
	m := hostSetupLock(h.Name)
	if err := acquireHealthLock(ctx, time.Now().Add(hostSetupWait), m.TryLock); err != nil {
		if errors.Is(err, ErrCancelled) {
			return ErrCancelled
		}
		return envf("host_setup %s: timed out after %s waiting for another run's install", h.Name, hostSetupWait)
	}
	defer m.Unlock()

	marker := ""
	if h.Check != "" {
		if _, err := e.hostSetupCmd(ctx, h, h.Check); err == nil {
			return nil
		} else if ctx.Err() != nil {
			return ErrCancelled
		}
	} else {
		marker = e.hostSetupMarker(h)
		if _, err := os.Stat(marker); err == nil {
			return nil
		}
	}

	e.Reporter.Event(stepID, "info", "host_setup "+h.Name+": installing")
	out, err := e.hostSetupCmd(ctx, h, h.Run)
	if ctx.Err() != nil {
		return ErrCancelled
	}
	if err != nil {
		return envf("host_setup %s: run failed (%v): %s", h.Name, err, tailStr(out, 1500))
	}
	if h.Check != "" {
		if cout, cerr := e.hostSetupCmd(ctx, h, h.Check); cerr != nil {
			if ctx.Err() != nil {
				return ErrCancelled
			}
			return envf("host_setup %s: check still failing after run (%v): %s", h.Name, cerr, tailStr(cout, 1500))
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
			return fmt.Errorf("host_setup %s: %w", h.Name, err)
		}
		if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
			return fmt.Errorf("host_setup %s: %w", h.Name, err)
		}
	}
	e.Reporter.Event(stepID, "info", "host_setup "+h.Name+": ok")
	return nil
}

func (e *Engine) hostSetupCmd(ctx context.Context, h config.HostSetup, script string) (string, error) {
	timeout := h.Timeout.D()
	if timeout == 0 {
		timeout = 15 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := os.MkdirAll(e.Layout.Root, 0o755); err != nil {
		return "", err
	}
	out, err := e.sh(cctx, e.Layout.Root, script, nil, timeout)
	if err == nil && cctx.Err() != nil {
		err = cctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		err = fmt.Errorf("exit %d", ee.ExitCode())
	}
	return out, err
}
