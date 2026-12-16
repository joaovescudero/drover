package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/joaovescudero/drover/internal/procgroup"
)

const ShellNote = "[drover:"

type Shell struct {
	Dir     string
	Script  string
	Env     *Env
	Extra   map[string]string
	Timeout time.Duration
	Grace   time.Duration
}

func (s Shell) Command(ctx context.Context) *exec.Cmd {
	env := s.Env.Clone()
	for k, v := range s.Extra {
		env.Set(k, v)
	}
	cmd := exec.CommandContext(ctx, "bash", "-o", "pipefail", "-c", s.Script)
	cmd.Dir = s.Dir
	cmd.Env = env.List()
	grace := s.Grace
	if grace <= 0 {
		grace = procgroup.DefaultGrace
	}
	procgroup.Configure(cmd, grace)
	return cmd
}

func (s Shell) Run(ctx context.Context) (string, error) {
	if s.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.Timeout)
		defer cancel()
	}
	cmd := s.Command(ctx)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	switch {
	case err == nil:
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		if s.Timeout > 0 {
			fmt.Fprintf(&b, "\n%s timed out after %s]", ShellNote, s.Timeout)
		} else {
			b.WriteString("\n" + ShellNote + " timed out]")
		}
	case errors.Is(ctx.Err(), context.Canceled):
		b.WriteString("\n" + ShellNote + " cancelled]")
	case errors.Is(err, exec.ErrWaitDelay):
		b.WriteString("\n" + ShellNote + " background processes still held output; stopped waiting]")
		err = nil
	}
	return b.String(), err
}
