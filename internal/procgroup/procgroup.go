package procgroup

import (
	"os/exec"
	"sync"
	"time"
)

const DefaultGrace = 10 * time.Second

var pending sync.Map

func Configure(cmd *exec.Cmd, grace time.Duration) {
	Set(cmd)
	cmd.WaitDelay = grace
	cmd.Cancel = func() error {
		err := term(cmd)
		pending.Store(cmd, struct{}{})
		time.AfterFunc(grace, func() {
			if _, ok := pending.LoadAndDelete(cmd); ok {
				_ = kill(cmd)
			}
		})
		return err
	}
}

func KillPending() {
	pending.Range(func(k, _ any) bool {
		if _, ok := pending.LoadAndDelete(k); ok {
			_ = kill(k.(*exec.Cmd))
		}
		return true
	})
}

func Stop(cmd *exec.Cmd, done <-chan struct{}, grace time.Duration) {
	_ = term(cmd)
	select {
	case <-done:
	case <-time.After(grace):
	}
	_ = kill(cmd)
	select {
	case <-done:
	case <-time.After(grace):
	}
}
