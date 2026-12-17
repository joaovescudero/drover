# 25. Push notifications and the APNs client

- Status: accepted
- Date: 2026-12-15

## Context

Run updates from workers can trigger APNs alerts to the Apple apps. APNs can be
slow or down. Workers repeat the same "still waiting" update on every report.
APNs answers 410 with a timestamp for tokens it considers invalid, which can race
with the app registering the same token again.

`push.APNs` talks HTTP/2 to Apple with token-based auth (an ES256 JWT). Apple
accepts a provider token aged 20 to 60 minutes, refuses a refresh more often than
every 20 minutes (`TooManyProviderTokenUpdates`), and treats repeated connects
and disconnects as abuse. Several goroutines send at once.

## Decision

Delivery (server):

- `enqueuePush` never blocks the HTTP handler. It does a non-blocking send to a
  bounded queue (`pushQueueSize`) and drops the job when the queue is full; a
  single goroutine sends.
- `hRunUpdate` reads the run's `Run.PendingKey()` before applying the update, and
  `pushAfterUpdate` notifies about a waiting run only when the key is new.
- APNs failures are reported with no run or project, so identical server-wide
  problems dedupe into one error report.
- On 410 `Unregistered`/`ExpiredToken`, `dropDevice` calls
  `store.DeleteDeviceIfStale` with the APNs timestamp, which deletes the token
  only if its `last_registered_at` is older, so a token registered again after
  that instant is kept.
- `push.Category` gives asks (`protocol.WaitingInput`) their own `INPUT` category, with no
  approve buttons, because approving from the notification would skip the
  questions.
- Device tokens are keyed by their lowercase hex value; registering a token
  again with another kind overwrites the row.

APNs client (`push`):

- `APNs.providerToken` caches the JWT for `TokenTTL` (45 minutes).
- `APNs.Send` retries exactly once after a 403 `ExpiredProviderToken`.
  `APNs.invalidate` clears the cache only if it still holds the token that
  failed, so a token another sender already renewed is kept.
- One shared `http.Client`, built in `NewAPNs`, keeps the HTTP/2 connection
  open.
- The server holds a `*push.APNs`. `APNs.Send` returns an `error` only for
  transport failures. Every APNs answer, including rejections, comes back in
  `Result`, and `push.Classify` maps each `Result` to an `Outcome`
  (`Delivered`, `Retry`, `DropToken`, `DropIfStale`, `Fatal`) that callers act
  on.

## Consequences

- Run updates stay fast even when APNs hangs; notifications can be lost under
  bursts or at shutdown.
- Removing the `Run.PendingKey()` check would notify devices on every repeated
  update. Adding the run id to APNs reports would break deduplication.
  Deleting tokens on 410 unconditionally would drop freshly registered devices.
- Provider-token churn stays within Apple's limits; a failing token causes at
  most one retry. Another sender (a relay) must keep the same error/`Result`
  split.
