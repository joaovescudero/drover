package engine

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/joaovescudero/drover/internal/agent"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/skillsrc"
)

func (e *Engine) ensureSkills(ctx context.Context, stepID string) error {
	p := &e.Bundle.Project
	if e.skillsDone {
		return nil
	}
	if !agent.HasSkillSources(p, e.HostExtras) {
		e.skillsDone = true
		return nil
	}
	run := func(ctx context.Context, dir, script string, env map[string]string, timeout time.Duration) (string, error) {
		if _, ok := env["HOME"]; ok {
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
		e.Reporter.Event(stepID, protocol.EventInfo, "skill "+entry+": fetching ("+src.Label()+")")
		s, err := skillsrc.Ensure(ctx, root, src, run)
		if err == nil {
			names := make([]string, len(s))
			for i, x := range s {
				names[i] = x.Name
			}
			e.Reporter.Event(stepID, protocol.EventInfo, "skill "+entry+": ok ("+strings.Join(names, ", ")+")")
		}
		return s, err
	}
	warn := func(msg string) { e.Reporter.Event(stepID, protocol.EventWarn, msg) }
	err := agent.SyncSkills(ctx, p, e.Layout, e.HostExtras, resolve, warn)
	if ctx.Err() != nil {
		return ErrCancelled
	}
	if se, ok := errors.AsType[*agent.SkillSourceError](err); ok {
		return envf("%s", e.Secrets.Redact(se.Error()))
	}
	if err != nil {
		return err
	}
	e.skillsDone = true
	return nil
}
