# 2. Single-writer SQLite store, change log and live stream

- Status: accepted
- Date: 2026-12-15

## Context

The control plane keeps all state in one SQLite file, shared by the HTTP
handlers, background sweeps and stream clients. Concurrent SQLite writers fail
with `SQLITE_BUSY`.

The dashboard and the iOS/macOS apps follow runs, queues, workers and run events
live through `GET /api/stream`. They must resume after a disconnect without
missing anything, even after old change rows are pruned. They sit behind proxies
and `URLSession`, which buffer the first bytes of a response and time out idle
ones.

## Decision

The store:

- `store.Open` sets `SetMaxOpenConns(1)`, so every statement is serialized
  through one connection.
- No code may use the store's connection while a `*sql.Tx` is open; it would
  deadlock, not fail. `store.CreateRunIfUnseen` calls `GetRun` only after
  `Commit`. `store.CycleTx` exposes only methods that run on its own
  transaction, and the callback given to `store.CompleteCycle` must use only
  that transaction, never `Server.store`.
- Every mutation of a run, queue or worker inserts a `changes` row through
  `recordChange` in the same transaction. `seq` is `AUTOINCREMENT`, so with one
  writer commit order equals `seq` order, and values are never reused after
  `PruneChanges`.
- `ChangeBounds` returns `min = max+1` for an empty table, so existing cursors
  stay valid.
- `Store.commit` calls `OnChange` after a successful commit. Set `OnChange`
  before the store is used concurrently.

The stream:

- Every streamed change is committed to `changes`/`events` before
  `hub.Notify`. The `hub` carries no data, only one-slot wake-up signals.
- The cursor is `<change_seq>.<event_seq>`, resumed with `Last-Event-ID` or
  `?after=`. `streamStart` forces a reset for a cursor that is unparseable, in
  the future, already pruned, or more than `streamMaxReplay` behind.
- `hStream` subscribes before it reads the bounds, so no write falls between
  the two.
- `changeMessages` sends the current state of each changed entity, coalesced.
  Clients may get the same state twice; they never miss a write.
- Project config lives in memory, not in the change log. A config change is
  sent as a bare `projects` message driven by `projGen`.
- `streamOut` uses a bounded queue and disconnects a slow client instead of
  stalling the others. Rows are closed before messages are queued.
- A 2 KiB prelude defeats first-bytes buffering, and pings run below common
  proxy idle timeouts.
- `markWorkersOffline` writes a change when a worker drops out of the online
  window, so clients see it go offline.
- `stopStreams` ends open streams on shutdown so `http.Server.Shutdown` does
  not hang.

## Consequences

- Writes are fully serialized; throughput is bounded by one connection.
- Calling a `Store` method from inside a transaction deadlocks rather than
  returning an error.
- Stream readers never see `seq N+1` without `N`, and pruning is safe for live
  cursors.
- Any new state that clients should see live must be written to the change log
  first.
