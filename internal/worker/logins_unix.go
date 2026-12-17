//go:build unix

package worker

import (
	"os"
	"os/exec"

	"github.com/creack/pty"
)

func startPTY(c *exec.Cmd) (*os.File, error) {
	return pty.StartWithSize(c, &pty.Winsize{Cols: loginTermCols, Rows: loginTermRows})
}
