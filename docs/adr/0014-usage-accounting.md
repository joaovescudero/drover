# 14. Usage accounting and the usage report

- Status: accepted
- Date: 2026-12-15

## Context

drover records the cost and tokens of every agent call. Workers resend updates
on retry; older data predates per-call capture and the provider column; a resumed
Claude Code session reports running session totals instead of the call's own
usage (run 261211 was charged $187 for about $80 of work). Cost is an API-price
estimate even on flat-fee subscriptions. `GET /api/usage` aggregates the ledger
in the operator's time zone.

## Decision

- `UsageRecord.ID` makes resends idempotent: `insertCalls` ignores a record
  whose id already exists.
- `Measured=false` means unknown, not $0.
- For a resumed session (`--resume`), `total_cost_usd` and `modelUsage` are
  session totals. `agent.Result.Cumulative` is set and `Result.Subtract`
  removes the previous `SessionTotal`; a total that went down is taken as the
  call's own. The engine's `callShare` subtracts the stored
  `State.SessionTotals` so each call is billed only for what it added.
- `UsageRows` and `SpentSince` synthesize legacy rows for runs and cycles from
  before per-call capture (whole cost at the last update, no tokens);
  `UsageSum.Legacy` counts them. `buildUsageReport` assigns legacy rows the
  project's configured provider.
- Each report breakdown (projects, workers, providers) ignores its own filter,
  so the list keeps showing the alternatives.
- The subscription fee multiple uses all calls on the login, ignoring filters.
- The server imports `time/tzdata` so `time.LoadLocation` works for `tz=` on
  hosts without zoneinfo.

## Consequences

- Cost reports never double count and stay continuous across the capture
  migration.
- Filtered views still show the full subscription value, by design.
- Removing the tzdata import breaks `tz=` on minimal containers.
