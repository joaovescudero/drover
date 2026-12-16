# 12. Autopilot cycles

- Status: accepted
- Date: 2026-12-15

## Context

The autopilot runs discovery cycles per project on one worker, with no human in
the loop. It spends a Claude subscription or API budget, starts the user's app,
and records ingests and findings. Workers can die mid-cycle, and a unique index
allows only one running cycle per project.

## Decision

- `store.ClaimCycle` first fails any running cycle of the project whose
  `lease_until` has passed (otherwise the unique index would block new cycles
  forever), then inserts, treating a UNIQUE error as "already running".
- Workers renew their cycles through `HeartbeatRequest.AutopilotCycles`.
- `hAutopilotResult` computes `subscriptionQuota` before calling
  `store.CompleteCycle`. That opens one transaction, first claims the cycle
  (lease still valid, same worker) so that `ExpireCycles`/`ClaimCycle` cannot
  fail it concurrently, runs the callback through `CycleTx` and marks it done.
  It commits once: either all ingests, findings and the finish are stored, or
  none. Stale or concurrent results get 409.
- The quota guard fails closed. `checkQuota` reads the 5-hour and 7-day
  windows of the subscription's `quota.State` (`quota.Evaluate`), where a
  reading is valid until its `ResetsAt` (or while `Usage.Fresh`, 5 h, without
  one) and 0% afterwards. With no percentage reading and no
  `budget_usd_per_day`, the reason is `quota_unknown` and no cycle runs. It
  also applies `State.Blocked` and `Budget.Active` from the subscription's
  `ai.quota`; both limits block.
- `startApp` refuses to start when the `ready` URL already answers (another
  process owns the port), requires the app to stay alive a moment after it is
  ready, and on stop sends SIGTERM and then SIGKILL to the whole process group
  it owns.
- The discovery agent has `Bash(git push:*)` disallowed and push disabled in
  its checkout, so it can never publish.
- Findings become tasks with `OriginAutopilot`
  ([ADR 7](0007-task-intake-and-origins.md)).

## Consequences

- There are no half-recorded cycles. A cycle whose lease expired cannot be
  completed (`ErrNotFound`).
- The autopilot never runs on an unknown quota, unlike run leasing, which fails
  open ([ADR 13](0013-subscription-quotas-and-pings.md)).
- Code in the `CompleteCycle` callback must not touch `Server.store`.
