//go:build !unix

package procgroup

import "os/exec"

// Set is a no-op: process groups are unix-only.
func Set(cmd *exec.Cmd) {}

// Term kills the leader process only.
func Term(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

// Kill kills the leader process only.
func Kill(cmd *exec.Cmd) error { return Term(cmd) }
