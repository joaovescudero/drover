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
- `hIngestResult` is idempotent for the worker that stored the result: if the
  row is `done` (or `run_failed`) for the caller with the same task key, or
  `failed` for the caller and the post is an error result, it answers 204 with
  no side effects (no second run, usage record or error report). Any other
  mismatch is still 409.
- `POST /api/worker/ingest/{id}/renew` renews one ingest claim and answers 204
  while the caller holds it as `processing`, otherwise 409.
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
- `deliver` in `internal/worker/result.go` is the one retry loop for
  results: it retries only temporary failures (`client.IsTemporary`:
  transport errors, 5xx, 429) with linear backoff in units of
  `Config.ResultBackoff`, and stops at once on success, 409 and any other 4xx.
- `Worker.postResult` uses `deliver` with `resultAttempts`; the caller's
  context stops the waits. Each attempt uses a context not derived from the
  caller's, so a stopping worker still reports.
- While it retries, the job stays in its `leasedJobs.held` set (`w.ingests`,
  `w.closes`) so the heartbeat keeps renewing its claim. `processIngest` puts
  every ingest of a claimed batch in the set up front, so items waiting behind
  a slow one do not go stale and get claimed by another worker. Ingest and close passes run in the
  background (`triggerIngest`, `triggerClose`) so the heartbeat is never
  delayed.
- A 409 means "claim lost". It is not an error of the worker. A resend of a
  stored result gets 204, so a lost response is not mistaken for a lost claim.
- Before creating a tracker task for an ingest, the worker calls `renew`. On
  409 it skips creation and posts nothing. On any other failure (transport,
  5xx, 404 from an older server) it proceeds.
- If the result post still gets 409 after a real tracker task was created
  (not an internal `IN-` task), the task is a duplicate. The worker comments
  on it, applies `transitions.closed` if configured, both through
  `tracker.Guard` with a fresh bounded context and without retries, and
  reports an error of kind `ingest`, op `orphan_task`, with the ingest ID and
  task key. The ingest itself is not marked failed.
- Events are sent before the result.
- `reporter.Update` holds terminal updates back; `reporter.finalize` sends them
  once, with the failure classification and a redacted message, through
  `deliver` with `finalizeAttempts` and a background context, so shutdown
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
- A lost claim can still leave a duplicate tracker task when task creation
  takes longer than the claim window, or when the worker gives up posting its
  result. The first case is commented and closed; the second only shows up as
  an `ingest_result` failure.
