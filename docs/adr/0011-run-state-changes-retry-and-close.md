# 11. Run state changes, decisions, retry and close

- Status: accepted
- Date: 2026-12-15

## Context

Runs are changed concurrently by workers, the dashboard (possibly from stale
tabs) and the server's own loops. Operators approve gates, cancel, retry and
close failed runs. Part of closing is external (a tracker comment or transition,
closing the PR) and is done by a worker, which can fail or die. Engine decisions
are keyed `<step>#<visit>`.

## Decision

State changes are conditional updates, never read-then-write:

- Cancel tries the transition, retries once, then answers 409. A running run is
  only flagged (`store.Cancel`); the worker stops it.
- `SetRepo` and `store.FinishIngest` are conditional, so a racing writer loses
  cleanly.
- `hDecision` accepts a decision only for the run's current `Run.PendingKey()`, and
  only once. It refuses change requests on gates that have no `changes_to`.

Retry:

- `store.RetryRun` deletes all stored decisions in the same transaction. A
  retried attempt restarts visit counters, so old keys would auto-apply.
- It refuses with `ErrCloseInProgress` while a live close lease exists; the
  check is in the `UPDATE`'s `WHERE`. It clears the close columns with
  `clearCloseSQL`.

Close is two-phase:

- Closing a failed run sets `Run.ClosedAt` at once, so it stops needing
  attention, but leaves the status `failed`. The external part is tracked in
  `Run.CloseStatus`.
- `store.CloseRun` sets `closed_at` and queues the external part (status
  pending, or skipped when there is nothing external) in one conditional
  update, so of a racing close and retry only one wins.
- Workers claim close jobs with `ClaimCloses` under `store.closeLease`.
  `FinishClose` succeeds only for the holder and merges the reported done steps
  with the stored `close_done`. Closing again (`RetryClose`) retries only the
  external part and keeps `close_done`.
- `CloseJob.Done` lists the `CloseStep*` steps an earlier attempt finished;
  `closer` skips them and counts a write blocked by `external_writes` as done.
  `CloseResult.Done` is cumulative.

## Consequences

- Duplicate clicks and racing workers get 409s instead of corrupting state.
- A retry wipes earlier approvals, so gates must be approved again.
- Close steps are idempotent across retries and workers.
