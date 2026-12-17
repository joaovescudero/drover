//go:build !unix

package worker

import (
	"os"
	"os/exec"
)

func startPTY(*exec.Cmd) (*os.File, error) { return nil, errLoginUnsupported }
