//go:build !unix

package procgroup

import "os/exec"

func Set(cmd *exec.Cmd) {}

func Term(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func Kill(cmd *exec.Cmd) error { return Term(cmd) }
