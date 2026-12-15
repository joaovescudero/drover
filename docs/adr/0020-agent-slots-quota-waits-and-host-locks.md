# 20. Agent slots, quota waits and host check locks

- Status: accepted
- Date: 2026-12-15

## Context

Agents are heavy on CPU, memory and rate limits, so a host bounds how many run at
once, and agent steps also wait for subscription quotas. Counting a slot wait
against the step timeout produced raw "context deadline exceeded" internal
errors. Health checks and host setup are shared by all runs of a worker process,
across projects; naive locking can deadlock or let a repair restart a tool that
another run is using.

## Decision

Slots:

- `slotSem` bounds concurrently executing agents with a limit that can change
  at run time (a channel cannot change size). Only executing agents hold a
  slot; lowering the limit never kills a running agent.
- `slotRunner.waitSlot` sends `SlotWait(true)` asynchronously, and
  `SlotWait(false)` only after it, before the agent starts. `SlotWait` leaves
  `reporter.last` untouched so `busyRuns` and `pendingWork` still count the
  run.
- An agent step's `timeout` applies per agent execution (`Request.Timeout`),
  not around the slot wait.

Quota waits:

- `waitQuota` (provider says the window is exhausted) waits for the reported
  reset plus `quotaMargin`, without holding a slot or using up retries. It
  gives up as a step failure after `quotaMaxWait` or `quotaMaxHits`.
- `waitQuotaGate` (`ai.quota` caps, [ADR 13](0013-subscription-quotas-and-pings.md))
  has no total limit and never interrupts a running call.

Host locks:

- `healthLocks` are per-name `RWMutex`es shared by the whole process. Steps
  hold the read side, repairs the write side, always taken in ascending name
  order.
- `acquireHealthLock` polls `TryLock`/`TryRLock` so waits can be cancelled and
  are bounded by the check's `wait`. A waiting repairer never blocks readers;
  the possible repair starvation is accepted and bounded.
- `hostSetupLocks` serialize each `host_setup` entry by name.

## Consequences

- No deadlock, whatever the order in `project.yaml`.
- Long quota windows hold runs instead of failing them.
