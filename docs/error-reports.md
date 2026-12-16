# Error reports

## Errors become issues

When **drover itself** fails with an unexpected error, in any
project, the server creates a report in the Inbox of a target project
(normally `drover`). That project's worker opens the issue and the run
goes straight on to refinement → implementation → PR, **without the approval gate**.

```yaml
# server.yaml
error_reports:
  enabled: true
  project: drover     # target; must have ingest.enabled
  labels: [bug]              # added to the project's tracker.create labels
  max_per_day: 5             # global limit of NEW reports per 24h
  dedup_window: 168h         # the same error does not generate a new report in this period
```

Absent or `enabled: false`: nothing changes. A target project that does not exist or has no
`ingest.enabled`: a warning in the log and the feature stays off.

**What counts**
- A `failed` run due to an unexpected error: panic, tracker/code host API error,
  git, invalid JSON from the agent, `claude exited`, template, corrupted state,
  `loop limit`, nonexistent step on resume, secrets/env, config not loaded.
- Failure to turn an Inbox briefing into a task (ingest).
- A duplicate tracker task left by an ingest whose claim was lost after the
  task was created (kind `ingest`, op `orphan_task`, sent by the worker with the
  ingest ID and task key on every occurrence; dedup folds them into one report).
- Server process: invalid project config (only when the error changes),
  reading the projects directory, requeue, sync of the external projects
  source (`projects_source`, after `config_grace`, once per error),
  projects sharing an `ai.subscription.id` with different `monthly_usd`
  (`subscription_fee`, after `config_grace`, once per project until fixed).
- Worker process (`POST /api/worker/errors`): project bundle/config/directories
  on the 1st occurrence; heartbeat, lease, intake polling and ingest only
  when they repeat (5 failures in a row or 10 min failing; a success resets). Reports
  sit in an in-memory queue (up to 50) and are sent when the
  server responds again.

**What does not count**: expected work failures (red CI, `command
failed`, rejection, `blocked`, CI/review/answer timeouts, `no changes to
push`, closed PR, `refusing to merge`), an explicit `next: fail` and cancelled
runs. Old workers (without `failure_kind`) do not generate reports.

**Dedup, limit and anti-loop.** The fingerprint is `kind + step_type/operation +
normalized message` (without IDs, numbers, hex, URLs, paths, timestamps and the project
id), so the same bug in several projects becomes a single issue. Within
`dedup_window` it only increments the count and the run gets the event `error already
reported: <link>`. Above `max_per_day`, nothing is created (a warning in the log and
an event on the run) and the error can be reported later. A run born from a
report (`{{.Task.Origin}}` = `error_report`) that fails with an internal error only
counts toward the original report; failures of a report's ingest and of the
worker sending reports do not generate a report.

**Invalid config only after `config_grace` (default 10m).** An invalid `project.yaml`
only becomes a report if the same error persists for that long — it covers the
window between the `git pull` of a new config and the rebuild/restart of the binary
that understands it. An unknown field gets a rebuild hint in the message.

**Not a bug.** In the drover workflow, when the implementation agent
of an `error_report` run answers `blocked` (e.g. binary/config
mismatch, network), the run comments the reason on the issue, closes the issue and
ends successfully (`on_blocked: blocked` → `not_a_bug` → `close_report`).

**Privacy.** The report carries only the project, run, worker/version, workflow,
step or operation, the error message (up to 2000 characters) and the last 10
`error`/`warn` events of the run (up to 500 each). It never carries the title, description,
spec or comments of the originating task. Before leaving the host, the worker
masks with `***` the secrets of the run's project, its own token and `Authorization`
headers; the server masks again the tokens it knows.

**Running without approval.** The report's ingest has `source:
error_report` and the task gets `Origin = error_report`; since the Inbox spec
review gate only stops `Origin == ingest`, the run proceeds on its own (it enters as
`queued` even with `start_run`/`auto_start` off). Refinement stays
the same, and the PR goes through the normal CI/review flow. If the cause is not
drover's, the agent answers `blocked` with an explanation. In the Inbox, these items
show up with the "⚠️ erro automático" (automatic error) badge, the count and the affected projects.
