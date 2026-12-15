package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

func TestWaitChecksConflictJumps(t *testing.T) {
	flow := strings.Replace(waitChecksFlow, "with: {interval: 10ms, timeout: 300ms}",
		"with: {interval: 10ms, timeout: 300ms, on_conflict: sync}", 1) + `
  - {id: sync, type: log, with: {message: "sync"}, next: checks}
`
	fv := &fakeVCS{origin: newOrigin(t), conflicts: 2}
	fixCI := 0
	e, rep, _ := setup(t, flow, nil, fv, waitChecksAgent(t, &fixCI))
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if fixCI != 0 || e.State.Visits["sync"] != 1 || e.State.Visits["checks"] != 2 {
		t.Fatalf("fix_ci=%d visits=%v\n%s", fixCI, e.State.Visits, strings.Join(rep.events, "\n"))
	}
}

func TestWaitChecksConflictFails(t *testing.T) {
	fv := &fakeVCS{origin: newOrigin(t), conflicts: 2}
	fixCI := 0
	e, rep, _ := setup(t, waitChecksFlow, nil, fv, waitChecksAgent(t, &fixCI))
	if _, err := e.Execute(context.Background()); err != nil {
		t.Fatal(err)
	}
	msg, _ := e.State.Steps["checks"]["error"].(string)
	if fixCI != 1 || !strings.Contains(msg, "merge conflicts") {
		t.Fatalf("fix_ci=%d error=%q\n%s", fixCI, msg, strings.Join(rep.events, "\n"))
	}
}

func TestWaitChecksStaleConflictIgnored(t *testing.T) {
	flow := strings.Replace(waitChecksFlow, "with: {interval: 10ms, timeout: 300ms}",
		"with: {interval: 10ms, timeout: 300ms, on_conflict: sync}", 1) + `
  - {id: sync, type: log, with: {message: "sync"}, next: checks}
`
	fv := &fakeVCS{origin: newOrigin(t), conflicts: 1}
	fixCI := 0
	e, rep, _ := setup(t, flow, nil, fv, waitChecksAgent(t, &fixCI))
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if e.State.Visits["sync"] != 0 || e.State.Visits["checks"] != 1 {
		t.Fatalf("visits=%v\n%s", e.State.Visits, strings.Join(rep.events, "\n"))
	}
}

func TestWaitChecksNoneIsEnvFailure(t *testing.T) {
	flow := strings.Replace(waitChecksFlow, "with: {interval: 10ms, timeout: 300ms}",
		"with: {interval: 10ms, timeout: 300ms, appear_timeout: 30ms, on_none: failure}", 1)
	fv := &fakeVCS{origin: newOrigin(t), checks: []string{model.CheckNone, model.CheckNone, model.CheckNone,
		model.CheckNone, model.CheckNone, model.CheckNone, model.CheckNone, model.CheckNone, model.CheckNone}}
	fixCI := 0
	e, rep, _ := setup(t, flow, nil, fv, waitChecksAgent(t, &fixCI))
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || err == nil || !strings.Contains(err.Error(), "CI never started") {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if fixCI != 0 || e.State.Cursor != "checks" {
		t.Fatalf("fix_ci=%d cursor=%s", fixCI, e.State.Cursor)
	}
}
