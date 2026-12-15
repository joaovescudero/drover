package worker

import (
	"os"
	"path/filepath"

	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/workspace"
)

func (w *Worker) wantsCleanup() bool {
	return w.cfg.CleanupWorkspaces == nil || *w.cfg.CleanupWorkspaces
}

func (w *Worker) discardWorkspace(run *protocol.Run, status string) string {
	if !w.wantsCleanup() || (status != protocol.StatusSucceeded && status != protocol.StatusCancelled) {
		return ""
	}
	l := workspace.NewLayout(w.cfg.DataDir, run.Project)
	if err := l.DiscardAttachments(run.ID); err != nil {
		w.log.Warn("could not remove run attachments", "run", run.ID, "project", run.Project, "err", err)
	}
	trash, err := l.DiscardRun(run.ID)
	if err != nil {
		w.log.Warn("could not remove run workspace", "run", run.ID, "project", run.Project, "err", err)
		return ""
	}
	return trash
}

func (w *Worker) removeTrash(run *protocol.Run, trash string) {
	if err := workspace.RemoveTree(trash); err != nil {
		w.log.Warn("could not remove run workspace", "run", run.ID, "project", run.Project, "dir", trash, "err", err)
		return
	}
	w.log.Info("run workspace removed", "run", run.ID, "project", run.Project)
}

func (w *Worker) purgeTrash() {
	ents, err := os.ReadDir(filepath.Join(w.cfg.DataDir, "projects"))
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		if err := workspace.NewLayout(w.cfg.DataDir, e.Name()).PurgeTrash(); err != nil {
			w.log.Warn("could not purge workspace trash", "project", e.Name(), "err", err)
		}
	}
}
