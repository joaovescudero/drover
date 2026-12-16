# 15. Automatic error reports for drover's own failures

- Status: accepted
- Date: 2026-12-15

## Context

drover files its own unexpected failures as tasks in the tracker of the
`error_reports` project (server.yaml `error_reports`). Failures happen across all
projects and hosts, concurrently, and the report tasks are themselves run by
drover. Laptops running workers lose wifi or sleep and fail every poll for a
while, and the most important failures happen exactly when the server is
unreachable. Reports end up in a tracker that others can read.

## Decision

What is reported:

- `report` turns internal run failures, ingest failures and process errors
  into an ingest briefing in the `error_reports` project. Its run skips the
  Inbox gate (`OriginErrorReport`).
- `reportRunFailure` reports only `FailureInternal`; work and environment
  failures are not drover bugs ([ADR 18](0018-step-outcome-classification.md)).
- Invalid config is reported only after `ConfigGrace`, to cover a `git pull`
  that lands before the binary is rebuilt.
- APNs failures are reported with no run or project, so identical server-wide
  problems dedupe into one report.
- `reportBriefing` carries only the redacted error and events, never the
  task's title, description or spec.

Deduplication and loops:

- `normalizeError` strips ids, numbers, hex, URLs, paths, timestamps, the step
  prefix and the project id so `fingerprint` dedupes across projects.
- `store.RecordError` checks the fingerprint window and the daily limit,
  upserts `error_reports` and creates the ingest in one transaction, so
  concurrent occurrences never produce two reports.
- Failures of runs created from an error report only bump the original
  (`BumpErrorReportFor`, `AntiLoop`) and never open a new report.

On the worker (`errTracker`):

- Bundle and project-dir errors are reported at once (`errTracker.fail`).
  Other failures (`failErr`) are reported once per streak, after `repeatCount`
  consecutive failures or `repeatFor`.
- Errors that `httpapi.IsNetwork` classifies as network (DNS, dial, reset, timeout, EOF)
  are reported only after `netRepeatFor` (30 minutes) of continuous failure.
  The latest error of a streak decides which rule applies.
- The network classification is by error type only (`errors.Is` /
  `errors.As` on `net.Error`, `*net.OpError`, `*net.DNSError`, EOF and
  deadline errors), never by message text. An error that lost its type is
  treated as non-network, which shows where the type is lost instead of
  hiding it. Text matching of network phrases is left to the engine's
  `transientPatterns`, whose input is subprocess output with no type.
- Reports wait in a bounded queue (`errQueueMax`, oldest dropped) and are
  flushed on the next successful heartbeat. A batch the server rejects, with
  any status code, goes back to the queue; reports are never dropped because
  of the status code, only when newer reports push them out of the queue.
  `/api/worker/errors` has existed since the first release, so there is no
  compatibility path for a control plane without it. A permanently rejected
  batch (for example 400 or 413) stays queued until `errQueueMax` newer
  reports replace it.
- A failure to send reports is never itself reported.

## Consequences

- At most one report per fingerprint per window, and no feedback loop from
  failing report tasks.
- Short outages make no noise; long ones make exactly one report per streak.
- Report content is safe to publish to a tracker.
- New failure paths must decide whether they are internal and must not feed
  the reporter recursively.
