# 22. Template data and the spec review gate

- Status: accepted
- Date: 2026-12-15

## Context

Workflow templates are written by users and form a contract. Run state is
persisted as JSON, which turns numbers into `float64`. Agents usually cannot read
the PR themselves (`gh pr` is disallowed). Inbox runs need the refined spec
reviewed by a user, but a workflow may already have its own approval.

## Decision

- `Engine.data` exposes built-ins with Go field names (`{{.Task.Key}}`,
  `{{.PR.URL}}`, `{{.Repo.Commands.test}}`) and step outputs under their
  lowercase keys.
- `failureData` always returns a map, so `{{.Failure.*}}` renders empty
  instead of failing.
- `normalize` round-trips step outputs through JSON and turns integral floats
  into ints, so comparisons like `gt .Steps.x.count 0` behave the same after
  persistence.
- `PullRequest.Body` is `json:"-"`, so it is never persisted. A prompt that
  mentions `.PR.Body` makes the engine call `refreshPR` first.
- `specReviewGate` stops only Inbox runs (`OriginIngest`) with review enabled.
  It is skipped when an approval that will actually run (`stepWillRun`)
  follows `task.update` before the next agent step. Only approvals that
  `followsSpecUpdate` append their comment to the spec.

## Consequences

- Renaming state fields or template keys breaks user workflows.
- A run never stops twice for the same spec.
