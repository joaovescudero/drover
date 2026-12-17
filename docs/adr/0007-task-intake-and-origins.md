# 7. Task intake, origins and Inbox gating

- Status: accepted
- Date: 2026-12-15

## Context

Tracker tasks become runs through intake polling, queues (a parent task with
ordered sub-tasks, [ADR 8](0008-task-queues.md)) and Inbox ingests. Each task
must give at most one run, and transient failures must be retryable without
creating a second tracker task. Some tasks are created by drover itself (error
reports, autopilot findings) or exist only inside drover.

## Decision

- `store.CreateRunIfUnseen` inserts the `seen_tasks` row and the run in one
  transaction. A failed insert leaves the task unseen, and the next poll
  retries.
- Tasks owned by an open queue (`QueuedTaskKeys`) are left out of intake, and
  `startQueueItem` marks item tasks seen, so intake never starts them.
- `ownedProjects` assigns each project's tracker polling to the first online
  worker by id, so intake happens once per project.
- `ingests.task_json` stores the created task so a `run_failed` ingest can
  retry run creation without the tracker (`BeginIngestRunRetry`). It is never
  exposed in `protocol.Ingest`.
- `hIngestResult` answers 204 even when run creation failed: a 5xx would make
  the worker retry and create a second tracker task.
- `Task.IsInternal()` (the `Internal` flag or an `IN-` key, which the store
  assigns as `Ingest.InternalKey`) marks tasks that exist only inside drover
  (ingest with external creation disabled: a blocked `task_create` returns
  `tracker.ErrKeptInternal` and the worker keeps the task internal); they are
  never synced with a tracker.
- `Task.Origin` is set by drover, not by the tracker. The engine copies it onto
  refreshed tasks so it survives refreshes.
- `startIngestRun` always starts runs for internal tasks, error reports and
  autopilot findings, tagging `Task.Origin`. Only `OriginIngest` is gated by
  Inbox spec review ([ADR 22](0022-templates-and-spec-review.md));
  `OriginErrorReport` and `OriginAutopilot` skip it, and autopilot tasks still
  follow `intake.auto_start`.

## Consequences

- Intake and queues never start a task twice.
- Tracker refreshes must not overwrite `Origin`.
- Workflows that want to gate autopilot tasks must test `.Task.Origin`
  explicitly.
