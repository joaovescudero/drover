package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
)

// mergeChecksFlow is the initech-default topology: checks → sync → … → merge,
// a failed merge going to sync, failed CI to fix_ci.
const mergeChecksFlow = `
steps:
  - {id: prepare, type: workspace.prepare}
  - id: implement
    type: agent
    with: {prompt: "implement", output: json}
  - {id: push, type: git.commit_push, with: {require_changes: true}}
  - {id: pr, type: vcs.open_pr, with: {body: "body"}}
  - id: checks
    type: vcs.wait_checks
    with: {interval: 10ms, timeout: 2s}
    on_failure: fix_ci
    max_visits: 5
  - {id: sync, type: git.sync_base, max_visits: 5}
  - id: resolve_conflicts
    type: agent
    when: "{{.Steps.sync.conflicts}}"
    with: {prompt: "resolve {{.Steps.sync.files_md}}", session: continue, output: json}
  - id: push_sync
    type: git.commit_push
    when: "{{.Steps.sync.updated}}"
    with: {message: "Merge base"}
    next: checks
  - id: merge
    type: vcs.merge
    with: {method: squash, require_checks: true, on_checks: checks}
    on_failure: sync
    next: end
  - {id: fix_ci, type: agent, with: {prompt: "fix ci", output: json}}
  - {id: push_fix, type: git.commit_push, with: {message: "Fix CI"}, next: checks}
`

func mergeChecksAgent(t *testing.T, fixCI *int) *fakeAgent {
	return &fakeAgent{act: func(dir, prompt string) string {
		switch prompt {
		case "implement":
			os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("ok\n"), 0o644)
		case "fix ci":
			*fixCI++
			os.WriteFile(filepath.Join(dir, "feature.txt"), []byte(fmt.Sprintf("fixed %d\n", *fixCI)), 0o644)
		default:
			t.Fatalf("unexpected prompt %q", prompt)
		}
		return "```json\n{\"summary\": \"x\"}\n```"
	}}
}

const headMovedErr = `PUT /repos/o/r/pulls/2203/merge: HTTP 409: {"message":"Head branch was modified. Review and try the merge again.","status":"409"}`

// Run 261209-f21c267a2c9b: the merge got a 409 "Head branch was modified",
// then saw the new head's CI pending; every failure went to sync, which had
// nothing to do and handed the run straight back to merge, until sync hit
// max_visits. With on_checks the run goes back to wait for CI and merges
// once it is green.
func TestMergeHeadMovedThenPendingWaitsForChecks(t *testing.T) {
	fv := &fakeVCS{origin: newOrigin(t), checks: []string{
		model.CheckSuccess, // checks
		model.CheckSuccess, // merge: then 409
		model.CheckSuccess, // checks
		model.CheckPending, // merge: new head's CI running
		model.CheckPending, // checks waits…
		model.CheckSuccess, // …until green; merge then sees success
	}}
	merges := 0
	fv.beforeMerge = func() error {
		if merges++; merges == 1 {
			return fmt.Errorf("%s", headMovedErr)
		}
		return nil
	}
	fixCI := 0
	e, rep, _ := setup(t, mergeChecksFlow, nil, fv, mergeChecksAgent(t, &fixCI))
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if !fv.merged || fixCI != 0 || e.State.Visits["checks"] != 3 || e.State.Visits["merge"] != 3 ||
		e.State.Visits["sync"] != e.State.Visits["checks"] { // sync only on the checks→merge path, never after a failed merge
		t.Fatalf("merged=%v fix_ci=%d visits=%v\n%s", fv.merged, fixCI, e.State.Visits, strings.Join(rep.events, "\n"))
	}
	events := strings.Join(rep.events, "\n")
	if !strings.Contains(events, "going to checks") || !strings.Contains(events, "checks are pending") {
		t.Fatalf("missing jump events:\n%s", events)
	}
}

const checksExpectedErr = `PUT /repos/initech-web/monorepo/pulls/2207/merge: HTTP 405: {"message":"Repository rule violations found\n\nRequired status check \"ci\" is expected.\n\n"}`

// Run 261209-a26e5eb5e147: right after a push no check had reported yet
// (CheckNone passes require_checks) and GitHub refused the merge with 405
// "Required status check is expected". With on_checks the run waits for CI.
func TestMergeChecksExpectedWaitsForChecks(t *testing.T) {
	fv := &fakeVCS{origin: newOrigin(t), checks: []string{
		model.CheckSuccess, // checks
		model.CheckNone,    // merge: no check yet, then 405
		model.CheckSuccess, // checks
		model.CheckSuccess, // merge
	}}
	merges := 0
	fv.beforeMerge = func() error {
		if merges++; merges == 1 {
			return fmt.Errorf("%s", checksExpectedErr)
		}
		return nil
	}
	fixCI := 0
	e, rep, _ := setup(t, mergeChecksFlow, nil, fv, mergeChecksAgent(t, &fixCI))
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if !fv.merged || e.State.Visits["merge"] != 2 || !strings.Contains(strings.Join(rep.events, "\n"), "still expects required checks") {
		t.Fatalf("merged=%v visits=%v\n%s", fv.merged, e.State.Visits, strings.Join(rep.events, "\n"))
	}
}

// Without on_checks the same scenario is the reported hot loop: merge→sync
// until sync's loop limit fails the run.
func TestMergeWithoutOnChecksLoopsThroughSync(t *testing.T) {
	flow := strings.Replace(mergeChecksFlow, ", on_checks: checks", "", 1)
	checks := []string{model.CheckSuccess, model.CheckSuccess}
	for i := 0; i < 20; i++ {
		checks = append(checks, model.CheckPending)
	}
	fv := &fakeVCS{origin: newOrigin(t), checks: checks}
	merges := 0
	fv.beforeMerge = func() error {
		if merges++; merges == 1 {
			return fmt.Errorf("%s", headMovedErr)
		}
		return nil
	}
	fixCI := 0
	e, rep, _ := setup(t, flow, nil, fv, mergeChecksAgent(t, &fixCI))
	status, err := e.Execute(context.Background())
	if status != protocol.StatusFailed || err == nil || !strings.Contains(err.Error(), "step sync ran 5 times") {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if fv.merged {
		t.Fatal("merged")
	}
}

// Failed checks at merge time go back to checks too, which routes the
// failure to fix_ci (not to sync).
func TestMergeFailedChecksGoToChecks(t *testing.T) {
	fv := &fakeVCS{origin: newOrigin(t), checks: []string{
		model.CheckSuccess, // checks
		model.CheckFailure, // merge
		model.CheckFailure, // checks → fix_ci → push_fix → checks
		model.CheckSuccess, // checks
	}}
	fixCI := 0
	e, rep, _ := setup(t, mergeChecksFlow, nil, fv, mergeChecksAgent(t, &fixCI))
	status, err := e.Execute(context.Background())
	if err != nil || status != protocol.StatusSucceeded {
		t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
	}
	if !fv.merged || fixCI != 1 || e.State.Visits["sync"] != 2 || e.State.Visits["merge"] != 2 {
		t.Fatalf("merged=%v fix_ci=%d visits=%v\n%s", fv.merged, fixCI, e.State.Visits, strings.Join(rep.events, "\n"))
	}
}

// Conflicts and a moved base still go to on_failure (sync), even with
// on_checks set.
func TestMergeConflictStillGoesToSync(t *testing.T) {
	for _, msg := range []string{
		"PUT /pulls/1/merge: HTTP 405: Pull Request has merge conflicts",
		`PUT /pulls/1/merge: HTTP 409: {"message":"Base branch was modified. Review and try the merge again."}`,
	} {
		t.Run(msg[len(msg)-20:], func(t *testing.T) {
			fv := &fakeVCS{origin: newOrigin(t)}
			merges := 0
			fv.beforeMerge = func() error {
				if merges++; merges == 1 {
					return fmt.Errorf("%s", msg)
				}
				return nil
			}
			fixCI := 0
			e, rep, _ := setup(t, mergeChecksFlow, nil, fv, mergeChecksAgent(t, &fixCI))
			status, err := e.Execute(context.Background())
			if err != nil || status != protocol.StatusSucceeded {
				t.Fatalf("status=%s err=%v\n%s", status, err, strings.Join(rep.events, "\n"))
			}
			if !fv.merged || e.State.Visits["sync"] != 2 || e.State.Visits["checks"] != 1 {
				t.Fatalf("merged=%v visits=%v\n%s", fv.merged, e.State.Visits, strings.Join(rep.events, "\n"))
			}
		})
	}
}

// The conflict output is still conflicts=true with on_checks set.
func TestMergeConflictOutputWithOnChecks(t *testing.T) {
	flow := strings.Replace(mergeChecksFlow, "on_failure: sync\n    next: end", "on_failure: failed\n    next: end", 1) +
		"  - {id: failed, type: log, with: {message: \"failed\"}}\n"
	fv := &fakeVCS{origin: newOrigin(t)}
	fv.beforeMerge = func() error { return fmt.Errorf("HTTP 405: Pull Request has merge conflicts") }
	fixCI := 0
	e, rep, _ := setup(t, flow, nil, fv, mergeChecksAgent(t, &fixCI))
	if _, err := e.Execute(context.Background()); err != nil {
		t.Fatalf("err=%v\n%s", err, strings.Join(rep.events, "\n"))
	}
	if c, _ := e.State.Steps["merge"]["conflicts"].(bool); !c || e.State.Visits["failed"] != 1 {
		t.Fatalf("merge out=%v visits=%v\n%s", e.State.Steps["merge"], e.State.Visits, strings.Join(rep.events, "\n"))
	}
}

func TestMergeOnChecksUnknownStep(t *testing.T) {
	flow := strings.Replace(mergeChecksFlow, "on_checks: checks", "on_checks: nope", 1)
	fv := &fakeVCS{origin: newOrigin(t)}
	fixCI := 0
	e, rep, _ := setup(t, flow, nil, fv, mergeChecksAgent(t, &fixCI))
	e.Execute(context.Background())
	msg, _ := e.State.Steps["merge"]["error"].(string)
	if fv.merged || !strings.Contains(msg, `on_checks: step "nope" does not exist in the workflow`) {
		t.Fatalf("merged=%v error=%q\n%s", fv.merged, msg, strings.Join(rep.events, "\n"))
	}
}
