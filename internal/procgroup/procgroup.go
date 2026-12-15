package procgroup

import (
	"os/exec"
	"sync"
	"time"
)

var pending sync.Map

func Configure(cmd *exec.Cmd, grace time.Duration) {
	Set(cmd)
	cmd.WaitDelay = grace
	cmd.Cancel = func() error {
		err := Term(cmd)
		pending.Store(cmd, struct{}{})
		time.AfterFunc(grace, func() {
			if _, ok := pending.LoadAndDelete(cmd); ok {
				_ = Kill(cmd)
			}
		})
		return err
	}
}

func KillPending() {
	pending.Range(func(k, _ any) bool {
		if _, ok := pending.LoadAndDelete(k); ok {
			_ = Kill(k.(*exec.Cmd))
		}
		return true
	})
}
