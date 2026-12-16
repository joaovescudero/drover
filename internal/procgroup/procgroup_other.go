//go:build !unix

package procgroup

import "os/exec"

func Set(cmd *exec.Cmd) {}

func term(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func kill(cmd *exec.Cmd) error { return term(cmd) }
