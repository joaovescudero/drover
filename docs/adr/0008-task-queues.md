# 8. Task queues are a pure state machine

- Status: accepted
- Date: 2026-12-15

## Context

A queue runs a parent task's sub-tasks in tracker dependency order. Its state
comes from three sources that can race: operator actions, tracker reads and run
outcomes. Every change must be auditable.

## Decision

- Package `queue` is pure. The store loads a `Queue` and its `Item`s, calls
  `Act` or `Reconcile`, and persists the result.
- Every transition goes through the `queueNext`/`itemNext` tables via
  `setQueue`/`setItem`, so an impossible change is an error, and every change
  is returned as a `Change` for the history.
- `Act` only applies the operator's intent. Callers must run `Reconcile`
  afterwards to free items and derive the queue state.
- An item starts only when each of its blockers is `done` (its PR merged) or
  `skipped`, never while the blocker's run is merely running or parked on CI or
  review.
- In `merge`, only items that have not started (waiting, held, ready) become
  `removed` when they are unlinked in the tracker.
- `store.advanceQueue` is the only writer of queue state. One transaction
  applies the operator action, the tracker snapshot and the run facts; any
  refused transition rolls everything back. It also refreshes `requires_os` of
  queued item runs from the tracker read.
- `hQueuePropose` requires the calling worker's run to be running, because
  `runs.worker_id` outlives the run ([ADR 10](0010-worker-api-and-job-delivery.md)).

## Consequences

- Queue rules are testable without a database. Adding a state means updating
  the tables.
- Skipping `Reconcile` after `Act` leaves stale item states.
- Unlinking a running sub-task does not abort its run.
- Queue state stays consistent at the cost of a larger transaction.
