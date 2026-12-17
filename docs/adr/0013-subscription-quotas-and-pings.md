# 13. Subscription quotas and usage pings

- Status: accepted
- Date: 2026-12-15

## Context

Several projects can share one provider login (`ai.subscription.id`) and set
caps on it (`ai.quota`: 5-hour %, 7-day %, USD per day). Providers report quota
per window (5 h, 7 d and per-model 7-day variants), sometimes partially,
sometimes with only a status and no utilization. Readings arrive asynchronously
from workers and go stale. The server gates leases and the worker gates its next
agent step with the same logic. The 5-hour window starts at the first use, so
operators ping the subscription on a schedule to open it predictably.

## Decision

Readings:

- `model.Usage.Pct` is the highest utilization across windows; `HasPct=false`
  means only `Status` is known.
- The 5-hour and 7-day readings are kept apart. The 7-day value is the maximum
  over the `seven_day*` variants (`IsSevenDay`).
- `agent.parseRateLimit` reads Claude Code's `rate_limit_event`:
  `unifiedWindows` with utilization supersede top-level fields, a top-level
  7-day value competes with the variants, and a rejected 7-day variant without
  utilization still marks the window rejected. Headless/API-key mode reports
  only status and reset. Both the top-level `utilization` and every
  `unifiedWindows.*.utilization` are 0-1 fractions of the window used (they
  come from the `anthropic-ratelimit-unified-*-utilization` headers), and are
  multiplied by 100 into `model.Usage` percentages with no guessing from the
  value's size. Values above 1 are real and mean the window ran past its cap,
  so they read as more than 100% and trip the configured caps. The unit was
  checked against the SDK schema shipped in Claude Code 2.1.341. Its shape is
  pinned by a verbatim fixture from a real CLI version in the agent tests;
  the over-cap and top-level fixtures there are built from the schema.
- Quota exhaustion is detected from a rejected event or known limit texts
  (`quotaText`), because the CLI can report it as a `success` result with
  `is_error`. It surfaces as `agent.QuotaError`: neither the work's fault nor
  drover's, retried after the window resets.
- `model.MergeUsage` keeps a window missing from the new reading while the old
  one's reset is still in the future. It never mutates its arguments and returns
  `next` itself when nothing changes. `store.SetUsage` stores only newer
  readings, merged this way.
- `FiveHourOpen` ignores readings older than 5 h.

Gating with `ai.quota`:

- `quota.Evaluate` blocks only when a cap is configured: a window at or above
  its cap, or a window the provider marked `rejected`. With no caps
  (`Caps.Zero`) nothing blocks, and an unknown usage % never blocks. This is the
  opposite of the autopilot guard ([ADR 12](0012-autopilot-cycles.md)).
- `window` falls back to the legacy `Usage.Pct/ResetsAt/Window` fields when the
  reading names that window, and treats a window past `ResetsAt` (or no longer
  `Usage.Fresh`, 5 h, without a reset) as 0%.
- The USD budget (`Budget.Active`) applies only to logins without any %
  reading. If the 24-hour spend cannot be read (`SpentUnknown`), an active
  budget blocks.
- `Caps.Min` (used by `subscriptionCaps`) combines the projects on one
  subscription per field as the smallest positive value; 0 means unset.
- `quotaStates` excludes blocked subscriptions from leasing while their runs
  keep their queue position. `cachedQuota` caches the state for 1 s, because
  every long-poll iteration asks.
- Heartbeat responses carry the state, including `State.Spent`
  (`HeartbeatResponse.Quota`, `QuotaSubs`), so the worker holds the next agent
  step and recomputes the budget on its own clock. A running call is never
  interrupted ([ADR 20](0020-agent-slots-quota-waits-and-host-locks.md)).
- `UsageProbe` triggers a minimal prompt when the quota is unknown.

Pings:

- `heartbeatPings` pings each subscription once per slot. `usage_pings` is
  keyed by subscription and slot, so `store.ClaimPingSlot` lets only one
  project or worker take a slot, across owners and restarts.
- Times skipped by a DST change have no slot. Slots more than `pingTolerance`
  late are recorded as missed.
- `subscriptionUsage` folds readings from oldest to newest.
- Ping state (`PingStatus`) is per subscription; `PingOK` means the 5-hour
  window is now open.
- Manual pings (`hPing`) ignore `skip_if_active`.

## Consequences

- Missing or misconfigured readings fail open for runs.
- Removing the legacy-field fallback breaks older readings, and workers depend
  on `Spent` being in the state they receive.
- Pings happen at most once per slot.
- Fixtures must be refreshed from real CLI output when its format changes.
