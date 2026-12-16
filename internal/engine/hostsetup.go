package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/textutil"
)

var hostSetupLocks sync.Map

func hostSetupLock(name string) *sync.Mutex {
	m, _ := hostSetupLocks.LoadOrStore(name, &sync.Mutex{})
	return m.(*sync.Mutex)
}

var hostSetupWait = 30 * time.Minute

func (e *Engine) hostSetupMarker(h config.HostSetup) string {
	sum := sha256.Sum256([]byte(h.Name + "\x00" + h.Run))
	return filepath.Join(e.Layout.HostSetup(), h.Name+"-"+hex.EncodeToString(sum[:8])+".done")
}

func (e *Engine) ensureHostSetup(ctx context.Context, stepID string) error {
	if e.hostSetupDone {
		return nil
	}
	for _, h := range e.Bundle.Project.HostSetup {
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
		if _, err := e.hostCmd(ctx, h.Check, hostSetupTimeout(h)); err == nil {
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

	e.Reporter.Event(stepID, protocol.EventInfo, "host_setup "+h.Name+": installing")
	out, err := e.hostCmd(ctx, h.Run, hostSetupTimeout(h))
	if ctx.Err() != nil {
		return ErrCancelled
	}
	if err != nil {
		return envf("host_setup %s: run failed (%v): %s", h.Name, err, textutil.Tail(out, 1500))
	}
	if h.Check != "" {
		if cout, cerr := e.hostCmd(ctx, h.Check, hostSetupTimeout(h)); cerr != nil {
			if ctx.Err() != nil {
				return ErrCancelled
			}
			return envf("host_setup %s: check still failing after run (%v): %s", h.Name, cerr, textutil.Tail(cout, 1500))
		}
	} else {
		if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
			return fmt.Errorf("host_setup %s: %w", h.Name, err)
		}
	}
	e.Reporter.Event(stepID, protocol.EventInfo, "host_setup "+h.Name+": ok")
	return nil
}

func hostSetupTimeout(h config.HostSetup) time.Duration {
	return cmp.Or(h.Timeout.D(), 15*time.Minute)
}
