# 10. Worker API status codes, job claims and result delivery

- Status: accepted
- Date: 2026-12-15

## Context

Workers report run updates, terminal states, ingest results, autopilot results
and close results over an unreliable network. A lost response makes the worker
retry something the server already stored; a lost terminal update leaves a run
`running` until its lease expires and it runs again. Close and ingest jobs have
external side effects (tracker comments, PR close, task creation) that must not
repeat. Workers retry on some status codes and give up on others, so the codes
are a contract across the fleet.

## Decision

Server side:

- On worker result endpoints (`hRunUpdate`, ingest and cycle results), 409
  means the row is no longer claimed or leased by the caller, and 500 means a
  store failure the worker must retry. `hIngestResult` uses one 409 message
  whatever the reason, so it reveals nothing.
- Requeue and terminal states keep `runs.worker_id`, so the owning worker can
  still read `/control`. Because of that, handlers that act for a run, such as
  `hQueuePropose`, also require status running; `hControl` deliberately does
  not.
- Only the worker holding a close job may post `hCloseResult`; others get 409.
- `workerHistory` stamps host samples with server time, so worker clock skew
  does not matter.

Worker side:

- `HeartbeatRequest.AutopilotCycles`, `ActiveIngests` and `ActiveCloses` renew
  those claims on every heartbeat. A worker that stops heartbeating loses them.
- `retryResult` in `internal/worker/result.go` is the one retry loop for
  results: it retries only temporary failures (transport errors, 5xx, 429)
  with linear backoff and stops at once on success, 409 and any other 4xx.
  `resultBackoff` resolves the backoff unit.
- `Worker.postResult` uses `retryResult` with `resultAttempts`; the caller's
  context stops the waits. Each attempt uses a context not derived from the
  caller's, so a stopping worker still reports.
- While it retries, the job stays in the `ingesting`/`closing` set so the
  heartbeat keeps renewing its claim. Ingest and close passes run in the
  background (`triggerIngest`, `triggerClose`) so the heartbeat is never
  delayed.
- A 409 always means "claim lost", even though it may also mean an earlier
  attempt was stored. It is not an error.
- Events are sent before the result.
- `reporter.Update` holds terminal updates back; `reporter.finalize` sends them
  once, with the failure classification and a redacted message, through
  `retryResult` with `finalizeAttempts` and a background context, so shutdown
  does not stop it.
- `startRun` never starts a second execution of a run already active on this
  host.
- On shutdown, runs are left `running`, so their lease expires and the server
  requeues them to the same host. `Worker.Run` returns only after the
  heartbeat loop ends, because that loop writes under `DataDir`.

## Consequences

- Results survive transient outages without repeating external writes.
- Callers must keep a job in the heartbeat set until `postResult` returns.
- Changing a status code changes retry behaviour across the whole fleet.
