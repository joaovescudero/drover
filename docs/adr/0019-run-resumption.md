# 19. Resumed runs continue the same visit and never repeat side effects

- Status: accepted
- Date: 2026-12-15

## Context

Runs resume after worker restarts, lease expiry, retries, or on another host.
Decision keys for approvals and asks (`<step>#<visit>`) come from visit counts.
Tracker comments and spec syncs are external side effects. Agent sessions live on
the host that created them.

## Decision

- `State.InStep` is kept when a step is interrupted, so a resumed run continues
  the same visit and a decision given for `gate#1` still applies.
- `State.Posted` records ask keys already commented. `stepTaskUpdate` resumed
  while `State.Review` matches its key goes straight to `reviewSpec` without
  saving or syncing again.
- `ensureWorkspace` treats origin (branch and PR) as the source of truth: a
  missing checkout is cloned again, and sessions from the old host are dropped.
- Leases that expire keep gates and affinity, and a still-executing worker
  reclaims its runs ([ADR 9](0009-run-leasing-and-routing.md)).
- Usage of a resumed agent session is billed per call
  ([ADR 14](0014-usage-accounting.md)).

## Consequences

- Resume is safe at any step boundary and across hosts, at the cost of losing
  the agent's conversation when the host changes.
- Any new step with side effects must record its own idempotency key in
  `State`.
