# 26. Live Activities and the Apple app contract

- Status: accepted
- Date: 2026-12-15

## Context

The iOS app follows runs through ActivityKit Live Activities fed by APNs.
ActivityKit ends an activity 8 hours after it started. The app may receive a new
update token for the same activity. iOS silently drops a Live Activity push it
cannot decode, and drops pushes whose `aps.timestamp` is older than the last one
it applied. High-priority pushes consume a per-activity budget.

## Decision

Tokens:

- `DeviceRegistration.PreviousToken` (only with `kind=liveactivity`) names the
  token being replaced. `store.ReplaceDevice` deletes it if it belongs to the
  same run, and the new row inherits its `created_at`. The upsert keeps
  `MIN(created_at)`, so the age only goes back.
- `device_tokens` has no foreign key to runs; runs are never deleted.
  `DeleteFinishedLiveActivities` drops tokens of finished or missing runs.
- Tokens end at `laMaxAge` (7 h 50 min from `created_at`), before ActivityKit's
  8 h limit (`ListLiveActivitiesCreatedBefore`). They are kept for
  `liveActivityGrace` after the run ends so the end push lands.

Updates:

- `scanLiveActivities` follows the store's change feed, so every origin of a
  run change (worker update, cancel, lease expiry, retry) can push. Its cursor
  advances only after the pushes are queued.
- The sent-state dedupe (`liveActivities`) is in memory; a resend after a
  restart is accepted.
- `liveActivityRegistered` sends the current state on registration, because
  the activity may have started from a stale run.
- `laPriority` uses `PriorityHigh` (10), which spends the activity budget,
  only for the end push and for approval or input waits; other updates use
  `PriorityLow` (5).
- `LAEvent.Timestamp` must be monotonic per run.

Payload contract:

- `laContentState` JSON keys must equal the `CodingKeys` of the app's
  `RunActivityContent`, with dates as Unix seconds.
- The golden files in `internal/push/testdata` are shared with the app
  repository (`ControlPanelKit/Tests/LiveActivitySupportTests/Fixtures`,
  checked by `make check-fixtures` there), so a key change must land in both
  repositories.

## Consequences

- Token rotation neither extends an activity's lifetime nor leaves stale
  tokens receiving pushes.
- Renaming a JSON field or changing units breaks the app and fails silently on
  the device; update the golden files and the app's fixtures together.
- Changing push priorities can get the app throttled.
