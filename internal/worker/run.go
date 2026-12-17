package worker

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

func (w *Worker) startRun(ctx context.Context, lr protocol.LeaseResponse) {
	run := lr.Run
	rctx, cancel := context.WithCancel(ctx)
	w.mu.Lock()
	if _, busy := w.active[run.ID]; busy {
		w.mu.Unlock()
		cancel()
		w.log.Warn("run leased again while still executing; keeping current execution", "run", run.ID)
		return
	}
	ar := &activeRun{cancel: cancel}
	w.active[run.ID] = ar
	w.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			w.mu.Lock()
			delete(w.active, run.ID)
			w.mu.Unlock()
		}()
		rep := newReporter(w.api, run.ID, w.redactToken, w.log, w.cfg.ResultBackoff)
		defer rep.Close()
		w.mu.Lock()
		ar.rep = rep
		w.mu.Unlock()
		status, err := w.runExec(rctx, run, lr.Task, rep)
		if errors.Is(err, errRequeuedOS) {
			w.log.Info("run requires another OS; requeued", "run", run.ID, "project", run.Project, "err", err)
			return
		}
		if ctx.Err() != nil {
			w.log.Info("worker stopping; run will resume later", "run", run.ID)
			return
		}
		msg := ""
		if err != nil {
			msg = err.Error()
			rep.Event("", protocol.EventError, msg)
		}
		if status == model.StatusCancelled {
			msg = "cancelled"
		}
		trash := w.discardWorkspace(run, status)
		rep.finalize(status, msg, classify(status, err))
		w.log.Info("run finished", "run", run.ID, "project", run.Project, "status", status, "err", err)
		if trash != "" {
			go w.removeTrash(run, trash)
		}
	}()
}

func (w *Worker) execute(ctx context.Context, run *protocol.Run, task *model.Task, rep *reporter) (status string, err error) {
	defer func() {
		if r := recover(); r != nil {
			status, err = model.StatusFailed, fmt.Errorf("panic: %v", r)
		}
	}()
	b := w.bundle(run.Project)
	if b == nil {
		return model.StatusFailed, fmt.Errorf("project %s config not loaded on this worker", run.Project)
	}
	sec, layout, env, err := w.projectDeps(b)
	if err != nil {
		return model.StatusFailed, err
	}
	rep.setRedact(func(s string) string { return w.redactToken(sec.Redact(s)) })
	tr, err := w.NewTracker(b.Project.Tracker, sec)
	if err != nil {
		return model.StatusFailed, err
	}
	extras := w.hostExtras()
	runner, err := w.newAgent(&b.Project, layout, env, sec, extras, rep, nil)
	if err != nil {
		return model.StatusFailed, err
	}
	st, err := engine.PrepareState(ctx, run, task, tr, func(msg string) { rep.Event("", protocol.EventWarn, msg) })
	if err != nil {
		return model.StatusFailed, err
	}
	if err := w.checkRunOS(ctx, run, st.Task.Labels, rep); err != nil {
		return model.StatusFailed, err
	}
	wf := b.WorkflowFor(st.Repo)
	if wf == nil {
		return model.StatusFailed, errors.New("no workflow")
	}
	w.mu.Lock()
	id := w.id
	w.mu.Unlock()
	rep.Event("", protocol.EventInfo, fmt.Sprintf("executing workflow %s (config %s) on %s", wf.Name, b.Version, id))
	eng := &engine.Engine{
		RunID: run.ID, Worker: id, Bundle: b, Workflow: wf, State: st,
		Layout: layout, Env: env, Secrets: sec, Tracker: tr, Agent: runner, Reporter: rep, HostExtras: extras,
		Attachments: w.fetcher(), NewVCS: w.NewVCS, QuotaGate: w.quotaGate(run.Project),
	}
	return eng.Execute(ctx)
}

var errRequeuedOS = errors.New("run requires another OS; requeued")

var workerOS = runtime.GOOS

func (w *Worker) checkRunOS(ctx context.Context, run *protocol.Run, labels []string, rep *reporter) error {
	goos, err := model.RequiredOS(labels)
	if err != nil {
		return err
	}
	if goos == "" || (goos == workerOS && goos == run.RequiresOS) {
		return nil
	}
	requeue := goos != workerOS
	path := client.Pathf("/api/worker/runs/%s/requeue-os", run.ID)
	if requeue {
		rep.flush()
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err = w.api.Do(cctx, "POST", path, protocol.RequeueOSRequest{RequiresOS: goos, Requeue: &requeue}, nil)
	if !requeue {
		if err != nil {
			rep.Event("", protocol.EventWarn, "could not record the os: requirement on the run: "+err.Error())
		}
		return nil
	}
	if err != nil {
		w.log.Warn("requeue for another OS failed", "run", run.ID, "err", err)
	}
	return fmt.Errorf("%w (requires %s, worker is %s)", errRequeuedOS, goos, workerOS)
}

type failureInfo struct{ kind, step, stepType string }

func classify(status string, err error) failureInfo {
	if status != model.StatusFailed || err == nil {
		return failureInfo{}
	}
	fi := failureInfo{kind: protocol.FailureInternal}
	var le *model.OSLabelError
	if engine.IsStepFailure(err) || errors.As(err, &le) {
		fi.kind = protocol.FailureTask
	}
	var se *engine.StepError
	if errors.As(err, &se) {
		fi.step, fi.stepType = se.StepID, se.StepType
	}
	return fi
}
