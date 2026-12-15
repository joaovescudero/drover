// Package procgroup runs commands in their own process group so a timeout
// or cancel terminates the whole tree (test runners, `cmd &` children...),
// not just the leader process.
package procgroup

import (
	"os/exec"
	"sync"
	"time"
)

// pending holds groups sent SIGTERM whose SIGKILL escalation timer has not
// fired yet; KillPending finishes them at once.
var pending sync.Map // *exec.Cmd -> struct{}

// Configure puts cmd in its own process group and makes context cancel
// (exec.CommandContext) send SIGTERM to the whole group, escalating to
// SIGKILL after grace. WaitDelay is set to grace so Wait returns even when a
// survivor still holds the output pipes. Call it before cmd.Start.
func Configure(cmd *exec.Cmd, grace time.Duration) {
	Set(cmd)
	cmd.WaitDelay = grace
	cmd.Cancel = func() error {
		err := Term(cmd)
		// WaitDelay expiry only kills the leader; SIGKILL the rest of the
		// group so children that ignore SIGTERM don't survive. Errors
		// (ESRCH once the group is gone) are irrelevant here.
		pending.Store(cmd, struct{}{})
		time.AfterFunc(grace, func() {
			if _, ok := pending.LoadAndDelete(cmd); ok {
				_ = Kill(cmd)
			}
		})
		return err
	}
}

// KillPending sends SIGKILL now to every group cancelled through Configure
// whose grace period is still running. A process about to exec(2) itself
// calls it: the escalation timers do not survive the exec.
func KillPending() {
	pending.Range(func(k, _ any) bool {
		if _, ok := pending.LoadAndDelete(k); ok {
			_ = Kill(k.(*exec.Cmd))
		}
		return true
	})
}
