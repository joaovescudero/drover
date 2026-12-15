package engine

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/skillsrc"
)

// ensureSkills fetches the external skill entries (project and host) that
// are not cached yet and installs every skill for the agent, once per
// Execute, before the first step (after host_setup, which may install the
// tools a command needs). A fetch failure is a host environment failure,
// like host_setup: the run stops at stepID and a retry starts again there.
func (e *Engine) ensureSkills(ctx context.Context, stepID string) error {
	if e.skillsDone || e.Project == nil {
		return nil
	}
	if !agent.HasSkillSources(e.Project, e.HostExtras) {
		e.skillsDone = true
		return nil
	}
	run := func(ctx context.Context, dir, script string, env map[string]string, timeout time.Duration) (string, error) {
		if _, ok := env["HOME"]; ok {
			// The steps' HOME, where host_setup installs tools (node…).
			home := e.Env.Get("HOME")
			if home == "" {
				home, _ = os.UserHomeDir()
			}
			env["DROVER_HOST_HOME"] = home
		}
		return e.sh(ctx, dir, script, env, timeout)
	}
	resolve := func(ctx context.Context, root, entry string, src config.SkillSource) ([]skillsrc.Skill, error) {
		if s, ok := skillsrc.Cached(root, src); ok {
			return s, nil
		}
		e.Reporter.Event(stepID, "info", "skill "+entry+": fetching ("+src.Label()+")")
		s, err := skillsrc.Ensure(ctx, root, src, run)
		if err == nil {
			names := ""
			for i, x := range s {
				if i > 0 {
					names += ", "
				}
				names += x.Name
			}
			e.Reporter.Event(stepID, "info", "skill "+entry+": ok ("+names+")")
		}
		return s, err
	}
	warn := func(msg string) { e.Reporter.Event(stepID, "warn", msg) }
	err := agent.SyncSkills(ctx, e.Project, e.Layout, e.HostExtras, resolve, warn)
	if ctx.Err() != nil {
		return ErrCancelled
	}
	var se *agent.SkillSourceError
	if errors.As(err, &se) {
		return envf("%s", e.Secrets.Redact(se.Error()))
	}
	if err != nil {
		return err
	}
	e.skillsDone = true
	return nil
}
