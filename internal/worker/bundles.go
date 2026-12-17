package worker

import (
	"context"
	"fmt"

	"github.com/joaovescudero/drover/internal/buildinfo"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/secrets"
	"github.com/joaovescudero/drover/internal/tracker"
	"github.com/joaovescudero/drover/internal/workspace"
)

func (w *Worker) redactFor(project, msg string) string {
	if project != "" {
		if sec, err := w.redactor(project); err != nil {
			msg = fmt.Sprintf("[message withheld: the secrets of project %s, needed to redact it, could not be loaded: %v]", project, err)
		} else {
			msg = sec.Redact(msg)
		}
	}
	return w.redactToken(msg)
}

func (w *Worker) redactor(project string) (*secrets.Resolver, error) {
	w.secMu.Lock()
	sec := w.secrets[project]
	w.secMu.Unlock()
	if sec != nil {
		return sec, nil
	}
	return w.loadSecrets(project)
}

func (w *Worker) loadSecrets(project string) (*secrets.Resolver, error) {
	sec, err := secrets.Load(w.cfg.DataDir, project)
	if err != nil {
		return nil, err
	}
	w.secMu.Lock()
	w.secrets[project] = sec
	w.secMu.Unlock()
	return sec, nil
}

func (w *Worker) redactToken(msg string) string {
	return secrets.RedactAuthorization(secrets.Mask(msg, w.api.Token))
}

func (w *Worker) syncBundles(ctx context.Context, versions map[string]string, update *protocol.WorkerUpdate) {
	var assigned []string
	for p, ver := range versions {
		w.mu.Lock()
		cur := w.bundles[p]
		w.mu.Unlock()
		if cur == nil || cur.Version != ver {
			files, err := bundleFiles(ctx, w.api, p)
			if err != nil {
				w.log.Error("fetch bundle", "project", p, "err", err)
				if ctx.Err() == nil {
					w.errs.fail("bundle", p, "fetch bundle: "+err.Error())
				}
				continue
			}
			b, err := config.BundleFromFiles(files)
			if err != nil {
				w.log.Error("invalid bundle", "project", p, "err", err)
				w.errs.fail("bundle", p, w.invalidBundleMsg(err, update))
				continue
			}
			w.errs.ok("bundle", p)
			layout := workspace.NewLayout(w.cfg.DataDir, p)
			if err := layout.Ensure(&b.Project); err != nil {
				w.log.Error("prepare project dirs", "project", p, "err", err)
				w.errs.fail("prepare_dirs", p, "prepare project dirs: "+err.Error())
				continue
			}
			w.errs.ok("prepare_dirs", p)
			w.mu.Lock()
			w.bundles[p] = b
			w.mu.Unlock()
			w.secMu.Lock()
			delete(w.secrets, p)
			w.secMu.Unlock()
			w.log.Info("project config loaded", "project", p, "version", b.Version)
		}
		assigned = append(assigned, p)
	}
	w.mu.Lock()
	w.assigned = assigned
	w.mu.Unlock()
}

func (w *Worker) invalidBundleMsg(err error, update *protocol.WorkerUpdate) string {
	self := w.upd.sha()
	if config.IsUnknownFieldErr(err) && self != "" && update != nil && update.SHA256 != "" && update.SHA256 != self {
		return fmt.Sprintf("invalid bundle: outdated worker (version %s); update the binary: %s", buildinfo.Version(), err)
	}
	return "invalid bundle: " + err.Error()
}

func (w *Worker) bundle(p string) *config.Bundle {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bundles[p]
}

func (w *Worker) projectTracker(b *config.Bundle, rec config.Recorder) (tracker.Tracker, *secrets.Resolver, error) {
	sec, err := w.loadSecrets(b.Project.ID)
	if err != nil {
		return nil, nil, err
	}
	tr, err := w.NewTracker(b.Project.Tracker, sec)
	if err != nil {
		return nil, nil, err
	}
	return tracker.Guard(tr, b.Project.ExternalWrites, rec), sec, nil
}

func (w *Worker) projectDeps(b *config.Bundle) (*secrets.Resolver, workspace.Layout, *workspace.Env, error) {
	p := &b.Project
	sec, err := w.loadSecrets(p.ID)
	if err != nil {
		return nil, workspace.Layout{}, nil, err
	}
	layout := workspace.NewLayout(w.cfg.DataDir, p.ID)
	env, err := workspace.NewEnv(p, layout, sec)
	if err != nil {
		return nil, layout, nil, err
	}
	return sec, layout, env, nil
}
