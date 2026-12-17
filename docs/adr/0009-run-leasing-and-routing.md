# 9. Run leasing, OS routing and load balancing

- Status: accepted
- Date: 2026-12-15

## Context

Workers on different hosts and OSes long-poll `/api/worker/lease`. Runs have
workspace affinity (a sticky worker), may require an OS through `os:` labels, may
be parked on a gate (approval, input, checks, review, slot), and lose their lease
when a host sleeps or loses the server. Without balancing, the closest worker wins
every race. Production incidents (initech #2184/#2186) left runs stuck for two
hours, sticky to a worker that had left the project.

## Decision

OS routing:

- `model.RequiredOS` maps `os:macos`, `os:darwin` and `os:linux`
  case-insensitively and returns `*OSLabelError` for unknown or conflicting
  labels. `insertRun` derives `requires_os` from it; an invalid label creates
  the run already failed (failure kind task) instead of queued forever.
- The worker calls `checkRunOS` after refreshing the task and before any step
  or external effect. On the wrong OS it flushes events, asks the server to
  requeue with the OS (`errRequeuedOS`, no finalize). If the requeue fails the
  run is dropped rather than run on the wrong OS.
- The API sets `Run.OSUnavailable` when no online worker of that OS serves the
  project.

Leasing:

- `store.Lease` applies the sticky, OS and `Yield` rules in SQL before the
  candidate `LIMIT`, so filtered-out runs cannot starve the others.
- Stickiness lapses after `store.RunSticky` offline, or when the worker is in
  `Yield.Unassigned`.
- `leaseYield` makes a caller step aside when another online worker serving
  the project (and the run's `requires_os`) has free capacity and fewer active
  runs. A run is left to that peer for at most `yieldGrace` (`Yield.Grace`).
  Pinned runs are never yielded, and a failure to list workers leases without
  balancing.
- `max_concurrent` counts running runs whose `waiting_for` is `''` or `slot`
  only.
- Runs of a subscription blocked by quota are skipped but keep their queue
  position ([ADR 13](0013-subscription-quotas-and-pings.md)).

Expiry and reclaim:

- `RequeueExpired` keeps the worker affinity, `waiting_for` and the gate
  prompt. The engine reports a gate only once, so clearing them would hide the
  approval form.
- A worker still executing a run whose lease expired must not lease it again
  fresh (`Yield.Executing`); its heartbeat reclaims it intact with
  `ReclaimActive`. A fresh `Lease` clears `waiting_for`.

## Consequences

- The lease SQL is complex, but it cannot run a run twice or lose a gate.
- Misconfigured OS labels fail fast. An OS mismatch costs one lease cycle.
- Load spreads across workers at the cost of up to `yieldGrace` of delay, even
  when the chosen peer never leases.
