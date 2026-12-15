# drover

AI agent orchestrator for software development: picks up tasks from the tracker
(Jira / GitHub Issues) or from the briefing inbox, **refines the task before
starting** (reviews it, researches the repo/web/Confluence and asks about whatever is missing),
implements it with an agent (Claude Code), runs tests,
opens a PR (GitHub / Bitbucket), fixes review feedback from bots, humans or AI, waits for CI
and merges — with a YAML workflow customizable per project.

A single Go binary (~14 MB, static) with three roles:

```
drover server -c server.yaml   # control plane + REST API (~20 MB RSS)
drover worker -c worker.yaml   # runs jobs on this host (~15 MB RSS + agents)
drover <command>               # CLI
```

This repo holds the backend (control plane, worker) and the CLI. The user
interfaces live in [drover-ui](https://github.com/joaovescudero/drover-ui): the
web dashboard (a static page the server serves when `web_dir` is set) and the
native iOS/macOS app. Both talk to the REST API described here. The UI sections
below describe what each screen does with the API.

## Architecture

```
             ┌────────────────────── control plane ──────────────────────┐
 browser ──▶ │ dashboard · REST API · SQLite (runs, events, approvals)   │
 CLI     ──▶ │ projects/<id>/{project.yaml, workflow.yaml, prompts/}      │
             └──────────▲───────────────────▲────────────────────▲────────┘
                        │ outbound HTTPS     │ (long-poll, no    │
                        │ (heartbeat/lease)  │  open port)       │
              ┌─────────┴──────┐   ┌─────────┴──────┐   ┌────────┴───────┐
              │ worker acme  │   │ worker globex   │   │ worker initech    │
              │ secrets/acme │   │ secrets/globex  │   │ secrets/initech   │
              │ claude login A │   │ claude login B │   │ claude login C │
              └───────┬────────┘   └───────┬────────┘   └───────┬────────┘
                 Jira+GitHub        Jira+Bitbucket       GH Issues+GitHub
```

- **Control plane** stores state and configs, serves the dashboard and hands out
  work. **It never sees secrets.**
- **Worker** connects outbound, receives only the projects it is allowed to run
  (`hosts:` in project.yaml) and, within them, only the tasks for its operating
  system (`os:` labels, see [Operating system per task](#operating-system-per-task)),
  polls the tracker, runs the workflow and reports events. Secrets stay only on the host, in `<data>/secrets/<project>.env` (0600).
- Runs are pinned to the worker that holds the workspace; if the worker goes down, the lease
  expires and the run goes back to the queue and resumes from the last step, preferably on the
  same host. If it resumes on another worker (or the directory is gone), the workspace
  is recreated from `origin/<branch>` (with the repo's `setup`), the agent sessions
  start over and a warning says that work not pushed from the previous host
  was lost. If the branch was never pushed but a PR already exists, the step fails asking for a
  retry from the beginning.
- When a run ends `succeeded` or `cancelled`, the worker deletes its
  workspace (`workspaces/<run>/`, with all repos) and its attachments
  (`attachments/<run>/`) before reporting the status. `failed` runs keep the
  workspace for the retry of the failed step. A retry of a finished run recreates
  the workspace from `origin/<branch>`, as in a host switch (unpushed work
  from a cancelled run is lost). The autopilot checkout
  (`workspaces/autopilot-<repo>`) is never deleted. To debug, turn it off with
  `cleanup_workspaces: false` in `worker.yaml`; a cleanup failure only produces a
  `warn` log on the worker.

### Isolation between projects

| What | How |
|---|---|
| AI account | Its own `CLAUDE_CONFIG_DIR` per project (`drover login <project>`), or an OAuth token / API key in the project's secrets. The host's AI credentials are never inherited. |
| Secrets | One file per project; a `secret:NAME` reference only resolves in the project's own file. Values are masked in logs. |
| Environment | Subprocess env built from scratch (PATH, LANG, …) + the project's `env`/`secret_env` (`"NAME?"` in `secret_env`: only when the host's secrets have the key). Nothing else leaks. |
| Git | Per-project `GIT_CONFIG_GLOBAL` (its own author), credential via in-memory askpass — the token is never on disk, in the remote or in the config. The agent does not receive the token. |
| Disk | `<data>/projects/<id>/` (0700): workspaces, claude login, gitconfig, tmp, optionally `$HOME` (`isolation.home: project`). The workspace and attachments of a `succeeded`/`cancelled` run are deleted when it ends (`cleanup_workspaces`, default `true`). |
| Process | Optional: one worker per project (its own token and OS user) via `projects:` in worker.yaml. |
| Hosts | `hosts:` in project.yaml restricts which workers receive the project. |
| Operating system | An `os:macos` / `os:linux` label on the task restricts which workers (among those in `hosts:`) run it. |

### Operating system per task

A task with the `os:macos` label (synonym `os:darwin`) or `os:linux`, in
GitHub Issues or Jira, is only run by a worker of that system. Example:
the iOS/macOS app tasks, which need Xcode, go to the Mac, and the Go
tasks of the same project run on any worker.

- Case and leading/trailing whitespace are ignored (`OS:MacOS`
  works). Without an `os:` label the task runs on any worker.
- It combines with `hosts:`: only a worker allowed in the project **and** of the
  requested system picks up the run.
- The worker reports its own system when asking for work. An old worker that
  does not report it never picks up runs with `os:` (the others continue as normal):
  update the workers (they update themselves through the control plane, see
  [Worker updates](#worker-updates)) along with the server. Old
  workers also do not perform the revalidation below.
- The requirement is read from the labels when the run is created and **revalidated
  by the worker at the start of execution**, after re-reading the task from the tracker, before
  any step, health check or external effect. This way a manual run
  (created with only the key) or a task whose label changed later ends up
  on the right system: if the worker is on another OS, the run goes back to the queue (event
  "requires macOS worker; returned to the queue by …", no failure and no effects) and a
  worker of the right OS runs it. In queues, the label re-read on the item's sync
  already updates the requirement of the waiting run.
- An invalid label (`os:windows`, `os:foo`) or a conflicting one (`os:macos` +
  `os:linux`) makes the run fail as a task error (`failure_kind=task`), with
  the message and an error event stating the valid labels. Fix the label and
  use **retry**: the revalidation decides again.
- While no online worker of that system serves the project, the run
  shows up as "waiting for macOS worker" in the dashboard, and the API
  (`GET /api/runs`, `GET /api/runs/{id}`) returns `requires_os` (`darwin`,
  `linux`) and `os_unavailable: true`.

### No GitHub App

Everything works with a **PAT** (fine-grained if the org allows it, otherwise classic with
`repo`) and **polling**: conditional requests with ETag (a 304 does not consume rate
limit), GraphQL for resolved/outdated review threads, check-runs +
statuses for CI, and the log of the failed Actions job for the agent to fix.
No webhook or app installed in the org. Orchestrator comments carry an invisible
marker so they are never mistaken for reviewer feedback.

## Refinement (before every task)

Every workflow starts by refining the task:

1. `confluence.search` (Acme) looks for related pages in Confluence.
2. `refine` — an agent in its own session reviews the task (goal, scope,
   acceptance criteria, affected modules, edge cases, tests), researches the
   repo, the web (WebSearch/WebFetch) and the Confluence pages, and returns
   `ready` + refined spec + at most 5 questions (with options and a recommendation).
3. `ask` — if it is not ready, the run stays `❓ input`: the questions show up in the
   dashboard (and as a comment on the task). You answer, proceed without answering
   (the agent decides and records its assumptions) or reject the task.
4. Back to `refine` with the answers (same session) until it is ready.
5. `task.update` writes the spec to the task (`sync: comment` in Jira, `description`
   in GitHub, with the original text preserved) and it becomes the description the
   implementation agents receive.

```bash
drover answer <run>                      # shows the questions
drover answer <run> -a "postgres" -a "until Friday" -m "notes"
drover answer <run> --proceed            # proceeds with assumptions
```

## What goes to the tracker and what stays internal

Each project defines what can be written to the company's system
(Jira, GitHub, Bitbucket). Whatever is blocked **never leaves drover**:
it stays in the run state and in the dashboard ("🔒 Mantido interno" (Kept internal) section), and the refined
spec still reaches the agents normally.

```yaml
external_writes:
  mode: internal        # all (default) | internal = everything blocked...
  task_status: true     # ...except what is allowed here
```

| Type | Covers |
|---|---|
| `task_create` | inbox creating a task in the tracker (blocked: becomes an internal task `IN-xxxx`) |
| `task_comments` | refinement questions, spec as a comment, `tracker.comment` |
| `task_fields` | title/description (`task.update sync: description`) |
| `task_labels` | labels (`label:`/`-label:` actions in GitHub, creation labels) |
| `task_status` | Jira transitions, close/reopen/assign/project in GitHub |
| `pr_comments` | comments and replies on the PR, posted AI review |

Opening and merging the PR always happens (and so does closing the PR when the operator
closes a failure, see [Closing failed runs](#closing-failed-runs)). As configured: Acme and Globex
only move status; Initech and drover write everything. It applies to any step,
including in custom workflows (the block is enforced in the
tracker/code host client, not in the YAML).

## Inbox (ingest)

**Inbox** tab in the dashboard (or `drover ingest <project> -f briefing.md`,
or stdin): paste a loose briefing → the worker creates the task in the tracker (To Do,
labels from `tracker.create`) → opens the run → refinement turns the briefing
into a spec, asking about whatever is missing. Enable it per project:

```yaml
tracker:
  create: { labels: [ai-agent], assignee: "@me" }   # jira: + project_key, issue_type
ingest: { enabled: true, start_run: true }
```

### Images (ctrl/cmd+V)

In the Inbox briefing, in the answers to refinement questions and in "Extra
notes", paste one or more images (png, jpeg, gif or webp, up to 10 MB each):
each one is uploaded to the control plane (SQLite `attachments` table) and goes into the
text, at the cursor position, as `![imagem-1.png](attachment:att_…)`, with a
thumbnail below the field. Submitting is blocked until the uploads finish.

- **Agents**: before each `agent` step, the worker downloads the images
  referenced in the prompt to `<data>/projects/<id>/attachments/<run>/` (outside
  the git checkout) and appends to the prompt an "Attached images" section with the
  path of each one (also passed as `--add-dir` to Claude Code). `refine`
  keeps the references in the spec, so `implement` receives them too.
- **Jira**: when the task is created (ingest), each image in the briefing becomes an attachment
  on the issue (`imagem-N.ext`); the description keeps the textual reference.
- **GitHub Issues**: if `gh` (with support for `gh issue create --attach`)
  is on the worker's `PATH`, the issue is created through it and the images appear
  in the body; the tracker token goes only to that process (`GH_TOKEN`), with an
  isolated `HOME`. Requires push access to the repo. Without `gh` (or if it fails), the
  issue is created through the API with only the textual reference and the worker logs a warning.
- Spec/sync (`task.update`) and comments carry only the textual reference; with
  `external_writes.task_create: false` nothing is sent to the tracker.

API: `POST /api/attachments?project=<id>&name=<name>` (admin, raw body; type
detected from the bytes; 400/413/415), `GET /api/attachments/{id}` (admin) and
`GET /api/worker/attachments/{id}` (only attachments of the worker's projects).

Runs created by the Inbox have `{{.Task.Origin}}` = `ingest` (preserved across
task refreshes; `error_report` for [automatically reported
errors](#errors-become-issues); empty for tracker intake and manual
runs).

### Inbox spec review

Every Inbox run **stops after the refined spec is written** (the
`task.update`) and waits for your decision, in any project and workflow; no
step is needed in `workflow.yaml`. The run stays `running` with
`waiting_for=approval` and the "Spec refinada" (Refined spec) shows open in the dashboard, with
three buttons:

- **Aprovar** (Approve): proceeds to implementation. The (optional) comment is
  appended to the spec the agents receive in `{{.Task.Description}}`, in the
  `**Notas do usuário na aprovação:**` (User notes at approval) section.
- **Pedir ajustes** (Request changes) (feedback required): the run goes back to the refinement step with the feedback in the prompt, continuing its session. The spec is
  regenerated, rewritten/synced with the tracker and the run stops again (if the
  refinement comes back with questions, it goes through `ask` first). The loops count toward the
  refine's `max_visits`.
- **Rejeitar** (Reject): ends the run as `failed`.

Via the CLI: `drover approve <run> [-m comment]`,
`drover approve <run> --changes "feedback"` and
`drover reject <run> -m reason`. Via the API: `POST
/api/runs/{id}/decision` with `{"approved": true, "comment": "..."}`,
`{"changes": true, "comment": "feedback"}` (no comment → 400) or
`{"approved": false}`.

```yaml
# project.yaml
ingest:
  enabled: true
  review_spec: true      # default; false = proceeds straight to implementation
  refine_step: refine    # default; step that receives the "Request changes" feedback
```

With the gate on, the `refine_step` must exist in the workflow, otherwise the
config is rejected. Tracker intake, manual runs, `error_report` and
`autopilot` do not stop. If the workflow already has an `approval` step right after
the `task.update` (before the next `agent`) whose `when` holds for the run, the
built-in gate is skipped so it does not stop twice; that `approval` gets
**Request changes** if it declares `with.changes_to: <step>` (without it, requesting changes is
refused). Only approvals right after a `task.update` append the comment
to the spec; later gates (merge etc.) do not change `{{.Task.Description}}`.
While waiting, the run occupies one of the worker's `capacity` slots; if the worker
restarts, you may need to decide again. A retry requires review again.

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
- Server process: invalid project config (only when the error changes),
  reading the projects directory, requeue, sync of the external projects
  source (`projects_source`, after `config_grace`, once per error).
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
`dedup_window` it only increments the count and the run gets the event `erro já
reportado: <link>` (error already reported). Above `max_per_day`, nothing is created (a warning in the log and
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

## Autopilot (continuous improvement loop)

Off by default. With `autopilot.enabled: true`, the worker that owns the project's
tracker (the same one as intake/ingest) runs cycles on its own:

1. checks the locks (paused? task limit? quota?) — if any blocks,
   it records `skipped` with the reason and tries again later;
2. updates a dedicated workspace (`<data>/projects/<id>/workspaces/autopilot-<repo>`),
   reset to `origin/<base_branch>`; nothing is committed and `git push` is blocked;
3. runs `setup`, `test`, `lint`, `autopilot.commands` and, with `autopilot.app`,
   starts the application (its own process group), waits for `ready`, runs the
   `e2e` and leaves the app up while the agent analyzes — then kills the group,
   even on error/cancellation. If `ready` is a URL and already responds before
   `start` (port held by another process), the app is not started. If the app
   does not come up, that becomes a high-priority suggestion (not a cycle error);
4. an agent in a new session (takes an `agent_slot`) reads the code and the outputs
   (last 200 lines of each, secrets masked) and returns
   `{"findings":[{"title","briefing","category","priority","fingerprint"}]}`
   (`prompts/autopilot.md`, or the built-in prompt). Invalid JSON = cycle `failed`, nothing is created;
5. each suggestion becomes an ingest `source=autopilot` (labels `tracker.create.labels`
   \+ `autopilot.labels`) and follows the normal flow: task in the tracker (or `IN-xxxx`
   if `task_create` is blocked) → refinement → run according to `intake.auto_start`;
6. the next cycle only starts when **all** tasks of the previous cycle
   have finished (run done/failed/cancelled or failed ingest). A cycle with no suggestions
   or that failed waits `idle_interval`. There are never two cycles of the same project at the same time.

```yaml
autopilot:
  enabled: true
  repos: [app]                 # default: all
  commands: [test, lint]       # names in repos[].commands; default test+lint
  focus: [bugs, tests, perf, security, docs]
  prompt_file: prompts/autopilot.md
  model: opus
  timeout: 45m
  labels: [autopilot]
  max_active_tasks: 3          # unfinished autopilot tasks
  max_tasks_per_cycle: 3
  max_tasks_per_day: 10        # rolling 24h window
  max_usage_pct: 80            # % of the subscription window (5h / 7d)
  budget_usd_per_day: 0        # fallback without %; 0 = off
  idle_interval: 6h
  dedupe_window: 720h
  app:                         # optional
    start: "./bin/server"
    ready: "http://127.0.0.1:8080/healthz"   # URL (2xx) or command (exit 0)
    ready_timeout: 2m
    url: "http://127.0.0.1:8080"             # {{.App.URL}} in the prompt, $APP_URL in commands
    e2e: ["npm run e2e"]
```

**Pipefail.** `setup`, `test`, `lint`, `commands` and `e2e` run as
`bash -o pipefail -c '<command>'`. That is why `curl … | grep -q X` or
`curl … | head` produce false failures: the reader exits early, closes the pipe, curl
fails with exit 23 ("Failure writing output to destination") and pipefail
brings down the whole command, even with a healthy app. Use a reader that consumes
everything — `curl -fsS "$APP_URL/" | grep X >/dev/null` — or save the response to a
file first (`curl -fsS -o index.html … && grep -q X index.html`).

**Quota.** Claude Code emits `rate_limit_event` in the stream-json
(`unifiedWindows.five_hour|seven_day.utilization`). The worker sends the most recent
reading of each project in the heartbeat; the lock uses the highest utilization among
the windows, and `status` `allowed_warning`/`rejected` counts as exceeded. The
reading is valid until `resetsAt` (after that it counts as 0 until another arrives). Before
each cycle **and before creating each task**, if `usage ≥ max_usage_pct`, the cycle
becomes `skipped: quota` and the dashboard shows the % and when the window resets; it comes back
on its own afterwards. Without a % (API key, CLI without the field) `budget_usd_per_day` applies
(sum of the project's `total_cost_usd` over the last 24h). With neither, the
autopilot **does not run** (`skipped: quota_unknown`, warning in the dashboard) — if there
has been no reading yet, the worker makes a minimal call to get one. The
`max_usage_pct` lock applies only to the autopilot; the autopilot also respects the
per-window ceilings of `ai.quota` and the lowest `budget_usd_per_day` between
`autopilot` and `ai.quota`. To hold back normal runs use `ai.quota` (below).

If the subscription quota runs out in the middle of a normal run (Claude Code
answers something like "You've hit your 5-hour limit", or the `rate_limit_event`
comes with `status: rejected`), the `agent` step **waits for the window to reset** and is
retried: the run stays `running` with `aguardando quota` (waiting for quota) (not "needs
you"), does not take an agent slot and the wait does not consume `retries`. The reset comes
from the event's `resetsAt`, plus a 2 min margin; without it, it waits 30 min. Cancelling
the run during the wait ends it immediately. If the step's total wait exceeds
8h (for example, the 7-day limit) or the quota runs out 3 times in a row, the step
fails as a task failure (`on_failure`), without opening an automatic internal-error issue.

**Editable limits.** The **🤖 Autopilot** tab of the dashboard (status, usage %,
next cycle or reason for the block, history with links to ingests,
tasks and runs, limits form, pause/resume/run now) or the CLI:

```bash
drover autopilot <project>                       # status + history
drover autopilot <project> --now | --pause | --resume
drover autopilot <project> --set max_usage_pct=60 --set idle_interval=2h
drover autopilot <project> --reset               # back to project.yaml
```

The overrides live in the control plane's SQLite, take effect on the next check (no
restart), survive restarts and win over the YAML; the dashboard shows the origin of
each limit. "Rodar agora" (Run now) skips only the `idle_interval` — locks and pause remain
in effect. Three failed cycles in a row pause the loop automatically.

**Duplicates.** A `fingerprint` or normalized title that is open, or was
created/rejected within `dedupe_window`, is not created again; the agent
receives that list in the prompt. Autopilot runs show up with the 🤖 badge and there is a
filter by origin in the runs list. Tasks get `{{.Task.Origin}}` =
`autopilot`: the Inbox spec review gate (`Origin == ingest`) does not stop
them; to require approval for them too, add an `approval` step with
`when: '{{eq .Task.Origin "autopilot"}}'` (and `with.changes_to: refine` to
accept change requests).

> ⚠️ **Autonomy.** With `intake.auto_start: true` and a workflow that merges
> (the case of the `drover` project itself), tasks created by the autopilot go
> all the way to auto-merge with no person in the path. The only brakes are the
> task and quota limits, the pause and the AI review/CI already in place. The
> defaults are conservative (3 active, 10/day, 80%); start with them and watch the
> first cycles.

### Host health (`health`)

Machine problems (a container VM without network after the Mac sleeps, Docker
stopped…) are not code bugs and the agent should not try to "fix" the
tests because of them. `health:` in `project.yaml` checks the environment before the
listed steps and repairs it on its own:

```yaml
health:
  - name: apple-container-network
    check: |                      # exit 0 = healthy
      ip=$(container list | awk '$1=="buildkit"{sub("/.*","",$6); print $6}')
      [ -n "$ip" ] && ping -c1 -t3 "$ip" >/dev/null
    repair: |
      container system stop && container system start && container builder start
    steps: [verify, fix_tests]    # steps that need the environment
    os: [darwin]                  # optional: only on macOS workers
    # hosts: [mac]                # optional: only on these workers
    wait: 15m                     # tries (up to 3 repairs) for this long
```

- `os` (the worker's GOOS: `darwin`, `linux`…) and `hosts` (worker name)
  limit where the check applies; empty = all. On a worker outside them the step runs
  without the check — use this in projects with workers of different OSes. To
  require the whole task to run on one OS, use the `os:` label (see
  [Operating system per task](#operating-system-per-task)).
- Unknown values are rejected (the config becomes invalid, it never silently turns
  the check off): `steps` must be the id of a step in some
  `*.workflow.yaml` of the project, `os` an exact lowercase GOOS (`macos` and
  `Linux` fail) and `hosts` `*` or a worker from `server.yaml`.

- The repair only runs when no other run on this worker is inside one of
  those steps (the steps hold the environment; the repair waits its turn).
- If it is still broken after `wait`, the run fails as **environment**: it does not
  go to `fix_tests`/`on_failure` and does not become a drover bug issue.
  Fix the machine and use retry from the step that failed.
- On macOS the worker holds a `caffeinate` while any run is executing
  (not while it is only waiting for approval), so the machine does not sleep in the middle.
  Turn it off with `keep_awake: false` in `worker.yaml`.

### Host dependencies (`host_setup`)

What the project needs installed on the worker (CLIs, MCP binary…) lives in
`project.yaml`, not in the machine's provisioning: a new worker installs it
on its own on the project's first run. Example with FigCraft on Linux:

```yaml
host_setup:
  - name: figcraft-cli
    os: [linux]                   # optional, as in health
    # hosts: [vultr-1]            # optional
    check: '"$HOME/bin/figcraft-cli" --version | grep -q 0.20.0'   # exit 0 = already installed
    run: |
      set -euo pipefail
      v=0.20.0; a=$(uname -m); [ "$a" = arm64 ] && a=aarch64
      f=figcraft-$v-linux-$a.tar.gz; t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
      curl -fsSL -o "$t/$f" "https://github.com/storytold/figcraft/releases/download/v$v/$f"
      tar xzf "$t/$f" -C "$t"
      mkdir -p "$HOME/bin" && install -m 755 "$t/figcraft-$v-linux-$a/bin/figcraft-cli" "$HOME/bin/"
    timeout: 10m                  # per command (default 15m)
```

- Runs before the first step the run executes on the worker (also on resume),
  in `project.yaml` order, with the same environment as the steps (the project's
  `HOME` with `isolation.home: project`).
- With `check`: `run` only when the check fails, and the check must pass afterwards.
  Changing the version in the check and in the run updates all workers on the next run.
- Without `check`: `run` runs once per worker and per entry content
  (marker in `<data>/projects/<id>/host_setup/`); editing `run` runs it again.
- Simultaneous runs install only once (lock by `name` on the worker).
- A failure is **environment**: the run stops at the first step, with no `fix_tests` or
  bug issue; fix it and use retry.
- `os` must be an exact GOOS and `hosts` `*` or a worker from `server.yaml`.
- `run` has no sudo: install into `HOME` (`~/bin`, `~/.local`); system
  packages belong in provisioning (`deploy/linux/startup.sh`, PR #245).

### Agent MCPs

Extra MCP servers for the agent live in `project.yaml` (they go to all
the project's workers along with the bundle). Example with headless
[FigCraft](https://github.com/storytold/figcraft/blob/main/docs/mcp.md),
confined to the run's checkout:

```yaml
ai:
  mcp_servers:
    figcraft:                       # stdio (default)
      command: ${HOME}/bin/figcraft-cli
      args: [mcp,
             --automation-read-root, "${DROVER_WORKSPACE}",
             --automation-write-root, "${DROVER_WORKSPACE}"]
    docs:
      type: http                    # http | sse
      url: https://mcp.example.com/mcp
      headers:
        Authorization: secret:DOCS_AUTH      # whole value, e.g. "Bearer ..."
```

- On each run the worker writes `<data>/projects/<id>/mcp/<hash>.json` (0600) and
  runs `claude --mcp-config` with it.
- `${VAR}` in `command`, `args` and `url` is expanded with the agent's environment;
  `${DROVER_WORKSPACE}` is the run's checkout (also exported to the
  agent). Unknown variables are left for Claude Code.
- `env` and `headers` accept refs (`secret:`, `file:`, `osenv:`) as the whole
  value, resolved on the worker, without `${}` expansion. A missing secret makes the
  step fail (it does not run without the MCP).
- The MCP binary must exist on every worker in `hosts:`: install it with
  [`host_setup`](#host-dependencies-host_setup), which runs on a new worker on its own.
- With `ai.allowed_tools` set, include `mcp__<name>`; with
  `permission_mode: bypassPermissions` (default) the tools are already allowed.
- MCPs can also be added from the **Projetos** (Projects) panel (below): the panel's wins over
  `ai.mcp_servers` with the same name, and the project's wins over the
  host's MCP (Workers page) with the same name.

### Configuration from the dashboard (Projects)

The dashboard's **Projetos** (Projects) page (`#/projects`, also in the phone's *Mais* (More) menu)
and the CLI edit a curated set of fields of each project **without
touching `project.yaml`** and without restarting anything. `project.yaml` remains
the base: each field shows whether it comes from it or from an override, "usar yaml" (use yaml)
reverts a field and "Voltar tudo ao project.yaml" (Revert everything to project.yaml) deletes all overrides.
Editing the file on disk keeps the overrides on top.

- Editable: `hosts`, `ai.model`, `ai.fallback_model`, `ai.timeout`,
  `intake.*` (enabled, interval, max_concurrent, auto_start),
  `ingest.enabled|start_run|review_spec`, `autopilot.enabled` and limits,
  `external_writes` (the whole block), the project's skills and MCP servers.
- Outside the panel: tracker, repos, secrets, workflows and prompts (on disk
  or in the [external source](#projects-from-an-external-source): a push to the configs repo
  reaches the server without a redeploy).
- The server applies it immediately (hosts, intake, ingest, autopilot, external
  writes). The overrides go in the bundle as `project.settings.json`, so the
  bundle version changes and the workers apply it on the next heartbeat. That name
  is reserved: a file with it in the project directory is ignored.
  Update server and workers together: an old worker ignores the overrides.
- Project skills are installed in its runs on any host, added to the
  host's; same name, the project's wins. A disabled skill is not installed.
- An override that would make the project invalid is refused (nothing is written).
  A project with an invalid `project.yaml` cannot be edited until it is fixed.
- The limits on the Autopilot page still apply on top of these.

```bash
drover projects                                  # OVERRIDES column
drover projects initech                             # project.yaml / override / effective
drover projects initech --set intake.max_concurrent=1 --set ai.model=sonnet
drover projects initech --set hosts=mac,linux --set autopilot.enabled=false
drover projects initech --set ai.model=yaml         # "yaml" removes the override
drover projects initech --json > s.json && drover projects initech --apply s.json
drover projects initech --reset                     # everything back to project.yaml
```

## Projects from an external source

The `projects/<id>/` directories (project.yaml, workflow.yaml, prompts/) can live outside
this repo and the host: in a **git repository** or in a **.tar.gz/.zip file
served over HTTPS**. One source per server, in `server.yaml`, added to the local
`projects_dir`:

```yaml
# server.yaml
projects_source:
  type: git                  # git | archive
  url: https://github.com/<owner>/<configs>.git   # https://, ssh:// or git@host:org/repo.git
  ref: main                  # git only: branch or tag (default main)
  path: projects             # subdirectory with one dir per project (default ".")
  interval: 1m               # default 1m, minimum 15s
  timeout: 60s               # per sync (default 60s)
  auth:                      # optional (public repo / pre-signed URL)
    token: osenv:DROVER_PROJECTS_TOKEN   # osenv:/file: ref, like admin_token
    username: x-access-token                    # git https (default)
```

- The server syncs every `interval` into `<data_dir>/projects-source/`
  (it only writes to `data_dir`; `/projects` can stay read-only) and the 15s
  loop re-reads the projects as usual. Workers receive the new bundle on the next
  heartbeat — they never access the source.
- **Refresh now**: a button on the "Origem dos projetos" (Projects source) card of the
  **Projetos** (Projects) page, `drover projects --refresh` or
  `POST /api/projects/refresh` (admin). It syncs and reloads immediately and
  returns the status; `GET /api/projects/source` shows the same status (type,
  URL without credential or query, ref, version, last sync, last change,
  last error). `drover projects` has the ORIGEM (origin) column
  (`local`/`git`/`archive`) and the dashboard has a badge on each project.
- **Same id in both places**: the local one wins; the conflict shows up on the card,
  on the project and in the CLI (and becomes an error report if it persists for
  `config_grace`).
- **Failures** (network, 401/403, nonexistent ref, corrupted file, missing `path`,
  limit exceeded): the last good version stays in use, the error
  shows up on the card and in the CLI and becomes a report (`error_reports`, operation
  `projects_source`) if it persists for `config_grace`. If the first sync
  fails, the server comes up with only the local projects. An invalid project in a
  commit stays on its last good version on its own; the others update.
- **git**: shallow clone of the `ref` (`--depth 1`) and then `fetch` + `reset --hard`
  (force-push works). If `url`/`ref` changed in server.yaml: it clones again on
  restart. Corrupted checkout: it clones again.
- **archive**: `GET` with `If-None-Match`/`If-Modified-Since` (a 304 does
  nothing), format detected from the bytes (gzip or zip), a single top-level
  directory (the `owner-repo-sha/` of the GitHub tarball) is stripped on its own. It refuses
  absolute paths or paths with `..`, ignores symlinks, hard links and devices, and
  has limits of 50 MB downloaded, 100 MB extracted and 10,000 entries. The version
  is the ETag or the short sha256 of the file.

**Authentication**

| Source | How | Fields |
|---|---|---|
| git https | in-memory `GIT_ASKPASS` (the binary itself) | `token`; `username` (default `x-access-token`, works for GitHub PATs; Bitbucket: `x-token-auth` or the app password user) |
| git ssh | `ssh -i <ssh_key> -o IdentitiesOnly=yes -o UserKnownHostsFile=<known_hosts> -o StrictHostKeyChecking=yes` | `ssh_key` (chmod 600) and `known_hosts`, both required; no `token`/`username` |
| archive | header `<header>: <scheme> <token>` (default `Authorization: Bearer`); with `username`, Basic `username:token` | `token`, `header`, `scheme` (`""` = raw token), `username` |
| no auth | public repo or pre-signed URL (S3) | — |

The credential belongs to the server (like `admin_token`), not to a project: the control
plane still does not see project secrets. It is re-read from the ref on every sync
(token rotation in a `file:` without restart) and never goes into a remote URL,
`.git/config`, argv, logs, errors, API or events; git/HTTP errors go through
a mask. Git runs with a clean env (its own `HOME`, no system/global config,
no prompt). The credential only goes over `https://` (`http://` only without
auth and on loopback), and a redirect to another host drops the auth
header (the GitHub tarball redirects to `codeload.github.com` with a signed
URL). A ref that does not resolve, an unreadable or too-open ssh key and
incoherent fields make startup fail with a message that omits the value.

**Examples**

```yaml
# GitHub, private repo over https (fine-grained PAT with only Contents: read)
projects_source: {type: git, url: https://github.com/acme/configs.git, path: projects,
  auth: {token: osenv:DROVER_PROJECTS_TOKEN}}

# Bitbucket (repo access token)
projects_source: {type: git, url: https://bitbucket.org/acme/configs.git,
  auth: {token: osenv:DROVER_PROJECTS_TOKEN, username: x-token-auth}}

# git over ssh with a deploy key
projects_source: {type: git, url: git@github.com:acme/configs.git, ref: v3,
  auth: {ssh_key: /config/projects_deploy_key, known_hosts: /config/known_hosts}}

# GitHub API tarball
projects_source: {type: archive, url: https://api.github.com/repos/acme/configs/tarball/main, path: projects,
  auth: {token: osenv:DROVER_PROJECTS_TOKEN}}

# GitLab (API archive with PRIVATE-TOKEN)
projects_source: {type: archive, url: "https://gitlab.com/api/v4/projects/123/repository/archive.tar.gz?sha=main",
  auth: {token: osenv:DROVER_PROJECTS_TOKEN, header: PRIVATE-TOKEN, scheme: ""}}

# S3 / any host with a pre-signed URL (renew the URL before it expires: an expired one becomes a visible 403)
projects_source: {type: archive, url: "https://bucket.s3.amazonaws.com/configs.zip?X-Amz-Signature=..."}
```

**Deploy key and known_hosts** (git ssh):

```bash
ssh-keygen -t ed25519 -N '' -C drover-configs -f projects_deploy_key
# GitHub: Settings → Deploy keys → Add (paste projects_deploy_key.pub, without write access)
ssh-keyscan -t ed25519 github.com > known_hosts     # check the fingerprint against the one published by the host
chmod 600 projects_deploy_key
# Docker: mount both in /config (see deploy/docker/compose.yaml) owned by uid 10001
```

**Configs repo CI**: run `drover validate <dir>` on every PR
so an invalid config never reaches the synced `ref`.

**Security.** Whoever publishes to the source controls the agents' prompts and
commands — the same power as whoever commits to `projects/` today. Use a protected
branch (mandatory review) on the `ref` and a read-only token.

**Rate limit.** The GitHub API tarball with ETag saves requests (304), but each
200 counts toward the REST API limit: with `interval: 1m` that is up to 60 per hour. `git
fetch` does not use the REST API.

## Usage and costs

The dashboard's **Uso e custos** (Usage and costs) tab (or `drover usage`): how much each
project, worker, provider/model, step and task consumed in a period, in US$ and
in tokens (input, output, cache read and written). Filters by period (today, 7
days, 30 days, this month or dates), project, worker and provider/model; days
follow the browser's time zone.

The US$ value is the `total_cost_usd` that Claude Code reports on each call:
an **estimate at API list price**. On a subscription nothing is charged per
call, so enter how much the plan costs and the page compares the two over the
period (e.g. "US$ 67 pagos · 6,1× em valor de API", i.e. $67 paid · 6.1x in API value):

```yaml
# project.yaml
ai:
  subscription: { id: acme-max, monthly_usd: 200 }  # id: projects on the same login share it (default: the project id)
```

The worker records each agent call (per step and per model) and sends it with
the run update or the autopilot cycle result. Runs and cycles
prior to this show up with only the total cost, without tokens, step or model.
`command` providers do not report usage: the call shows up as "sem dados de
uso" (no usage data), never as US$ 0.

### Subscription ping (5h window)

The Claude subscription's 5h window starts at the first message and resets 5h
later. So that it resets at a predictable time (e.g. 11:00, in the middle of the
workday), the project's owning worker can send a minimal prompt (`haiku`,
"Reply with OK.") at fixed times:

```yaml
# project.yaml (only ai.provider: claude-code with a subscription login, without ai.api_key)
ai:
  ping:
    enabled: true
    times: ["06:00", "11:05"]   # HH:MM in the time zone below
    tz: America/Sao_Paulo        # IANA; default UTC
    skip_if_active: true         # default: does not ping if the 5h window is already open
```

- Projects with the same `ai.subscription.id` do a single ping per time.
- The time has a 30 min tolerance; with no worker online in that interval,
  it is recorded as missed and not recovered. The state lives in the server's
  database: restarting the server or worker does not repeat a time.
- A failure (timeout, invalid login, `rejected` limit) is recorded with the
  message and not retried until the next time.
- The ping uses an agent slot like the quota probe, does not become a run and the cost
  stays only in the worker log.
- Manual ping: "Pingar assinatura agora" (Ping subscription now) button on the project page or
  `drover projects ping <id>` (runs on the owner's next heartbeat,
  even with the window open; with no worker online it answers 409).
- The project page shows the last ping, the next one and when the 5h window
  resets. `ai.ping.*` can also be edited from the dashboard (override).

### Maximum quota per subscription (`ai.quota`)

To leave some of the subscription for manual use or for other projects on the
same login, set usage ceilings. When any is reached, drover
**does not start new runs** of that subscription (they stay `na fila` (queued), without losing their
position) and **holds the next `agent` step** of runs in progress until the
window that blocked resets (`running` · `aguardando cota` (waiting for quota), with the message
"cota de 7 dias configurada (70%) atingida: 72% usado, retoma em …" (configured 7-day quota (70%) reached: 72% used, resumes at …)). On
reset, everything comes back on its own; cancelling during the wait works.

```yaml
# project.yaml
ai:
  quota:
    max_5h_pct: 90         # 5h window; 0/absent = no ceiling
    max_7d_pct: 70         # 7-day window (the highest among seven_day and seven_day_opus/sonnet… applies)
    budget_usd_per_day: 0  # fallback for logins without % (api_key, provider: command); 0 = off
```

- Projects with the same `ai.subscription.id` share the quota: each field's ceiling
  is the **lowest value > 0** among them (set in just one, it applies to
  all), the reading is the newest among them and the budget sums the spend of
  all over the last 24h.
- The ceiling is soft: it prevents *starting* steps above the limit. An agent
  call already in progress is not interrupted and may go a little over the ceiling.
  Non-agent steps (commands, git, PR, CI, review) carry on.
- Waiting on the configured ceiling does not have the 8h limit of exhausted quota: a
  7-day window can take days. With no known reset, it re-evaluates every 30s.
- The US$/day budget only applies when the login does not report %: it holds until the
  oldest spend leaves the rolling 24h window.
- `status: rejected` on a window is still a real exhaustion; with
  `ai.quota` configured it also holds leases. `allowed_warning` does not
  hold normal runs (only the autopilot).
- Unknown quota (no reading and no budget) does not block runs. Without
  `ai.quota`, nothing changes. Scheduled pings and quota probes do not go through the lock.
- The project page shows, per window, the usage, the ceiling, the reset and whether it is
  blocking, plus the budget and the source; the fields can also be
  edited from the dashboard (override, with "usar yaml" (use yaml) to clear) or with
  `drover projects <id> --set ai.quota.max_7d_pct=70`. The same state
  comes out in `drover projects <id>` and in the `quota` field of `GET /api/projects`.

```bash
drover usage                                   # last 30 days, by project
drover usage --from 2026-11-01 --to 2026-11-30 --by task
drover usage -p acme --by step               # --by project|worker|provider|step|task
```

## Workflow

Steps run in sequence; `next` / `on_failure` allow loops (with
`max_visits` as a guard), `when` skips steps, `retries`/`timeout` per step.
In `agent` steps, `timeout` limits each agent execution; waiting for a
slot (`agent_slots`) does not count. A step that exceeds `timeout` fails as a
task failure (follows `on_failure`) and is not retried.
In `agent` steps, `on_blocked` diverts only when the agent answers
`"blocked": true` (without it, `on_failure` applies). `on_no_code` diverts when
the agent answers `"no_code": true` (a tracker-only task, or one already done on the
base): the engine requires `reason` and checks that the branch is identical to the base (no
pending files or commits ahead); if not, the step fails. Without
`on_no_code`, the field is ignored. When jumping to `fail`, the run's message
includes the last error that was diverted.

Each step has a required `id` (unique; used in `next`, `on_failure`,
`{{.Steps.<id>}}` and in retry) and an optional `name`: a readable title for the step,
shown in the dashboard (chips in the Workflow section, the Retry select and the Etapa (Step) field) and
in the event log (`▶ <name> (visit N)`). It is literal text (no template); if
absent, the dashboard shows the `id` and the log shows the `type`.

```yaml
steps:
  - id: refine
    name: "Task refinement"
    type: agent
    with: { prompt_file: prompts/refine.md, output: json }
```

| Type | Does |
|---|---|
| `tracker.transition` / `tracker.comment` | moves/comments on the task (logical names mapped in `tracker.transitions`) |
| `workspace.prepare` | picks the repo (`match` rules), clones, creates the branch, runs `setup` |
| `agent` | runs the agent with `prompt`/`prompt_file`; `session: new\|continue`, `model`, `output: json` (fields become the step's output; `blocked: true` fails the step). With `set_base: true`, a `base_branch` in the JSON changes the run's base (see [Base per run](#base-per-run)) |
| `shell` | runs a command in the workspace (`{{.Repo.Commands.test}}`); exit ≠ 0 fails |
| `git.commit_push` | commits what is left and pushes (`require_changes`, `force`). On the **first** push (branch does not exist on origin yet) it rebases the branch onto `origin/<base>`, where `<base>` is the step's `with.base`, else the `workspace.prepare`'s `base`, else the repo's `base_branch`; this way the PR does not revert commits that landed on the base during the run (GitHub refuses tokens without the `workflow` scope when one of them touched `.github/workflows`). On conflict the rebase is aborted and the branch goes as is (`warn` event). Later pushes do not rewrite the branch: use `git.sync_base`. `rebase: false` turns it off |
| `git.sync_base` | merges `origin/<base>` into the branch (no force push). Without conflict: `updated=true`; with conflict it leaves the merge in progress with `conflicts=true`, `files`, `files_md` for an agent to resolve — the following `git.commit_push` concludes the merge and refuses to commit if a conflict marker is left. `vcs.merge` fails as a step (routable via `on_failure: sync`) when the PR has a conflict |
| `vcs.open_pr` | opens (or reuses) the PR |
| `vcs.wait_review` | waits for review/comments from `authors` after the last push; output `count`, `approved`, `comments_md` |
| `vcs.reply_comments` | replies to (and resolves) the comments, with replies generated by the agent |
| `vcs.wait_checks` | waits for CI on the last commit; fails with a summary + log of the broken checks. `on_conflict: <step>` diverts immediately if the PR has a conflict with the base (PR CI does not run in that case); `on_none: failure` stops the run as an environment problem if no check shows up (CI never started), without calling a fix agent |
| `vcs.merge` | merge (only with green checks by default: `require_checks`, `method`). `on_checks: <step>` (normally the `vcs.wait_checks`): with checks not green (pending or failure) or the PR head changed between the read and the merge (GitHub 409 "Head branch was modified"), it jumps to that step without error (`checks`/`head_moved` in the output) to wait for CI again, instead of falling into `on_failure`. Conflict (`conflicts=true`) and a changed base still go to `on_failure` |
| `confluence.search` | searches pages (CQL/text) in the configured spaces; output `md` for the prompt |
| `ask` | questions for the user (`questions_from: <step>`), waits for an answer in the dashboard/CLI |
| `task.update` | writes the title/refined spec to the tracker and to the run |
| `queue.propose` | reads the task's sub-tasks and their "blocked by" in the tracker, refuses an empty or cyclic plan and opens a `proposed` queue (see [Queues](#sub-task-queues)); output `queue`, `children`, `blocked` |
| `vcs.comment`, `approval`, `log`, `set` | PR comment, human gate (approve/reject in the dashboard/CLI with feedback; `changes_to: <step>` enables "Pedir ajustes" (Request changes)), log, variables |

### Base per run

The run starts from the repo's `base_branch` (or the step's `with.base`). When the
change has to go to another branch (e.g. `release/3.0.4` because of a native
dependency), the run changes its base. Only a branch listed in the repo is valid:

```yaml
repos:
  - name: monorepo
    base_branch: main
    base_branches: ["release/*"]   # glob patterns; in addition to base_branch
```

The run changes base in two cases:

- An `agent` step with `set_base: true` returns `"base_branch": "release/3.0.4"`
  in the JSON. Use it in refinement (the decision comes out in the spec) and in the review
  fix (the reviewer pointed to the wrong branch).
- Someone redirects the run's PR on GitHub/Bitbucket. `vcs.wait_checks` and
  `git.sync_base` read the PR's base and follow it.

On a change, the engine redoes the run's own commits on top of `origin/<new base>`
(`rebase --onto`, only the commits that are not on the old base), force pushes
with lease if the branch is already on origin and redirects the open PR. From then
on `git.sync_base`, the first push, the PR and `{{.Repo.BaseBranch}}` in the
prompts use the new base. A base outside the list fails the step (via `set_base`) or
produces a `warn` and is ignored (redirected PR). If redoing the commits conflicts
(they depend on something only the old base has, such as a release cut before
`main` moved), the rebase is aborted and the run changes base by merge: the branch
keeps its history, receives `origin/<new base>` by merge and the PR is
redirected; the PR then also carries the old base's commits that are missing
from the new one. If the merge conflicts, it is left to `git.sync_base` (and the
conflicts agent).

Go templates in every `with`, `when` and prompts: `{{.Task.Key}}`, `{{.Task.Title}}`,
`{{.Task.Description}}`, `{{.Task.Origin}}` (`ingest` if it came from the Inbox), `{{.Repo.Name}}`, `{{.Repo.Commands.test}}`,
`{{.Repo.BaseBranch}}` (the run's current base),
`{{.PR.URL}}`, `{{.Branch}}`, `{{.Vars.x}}`, `{{.Steps.<id>.<field>}}`.
Functions: `lower upper slug trim trunc join json default indent num len0 contains`.
`drover validate` checks structure and templates (a wrong field is an error).

### The three projects (`examples/projects`)

- **acme** — Jira (one board, several repos routed by component/label),
  GitHub without an app. implement → tests/lint (fix loop) → PR → wait for the review
  bot, fix and reply to each comment → green CI (fix loop) → squash
  merge → Jira Done.
- **globex** — Jira + Bitbucket monorepo, no CI, human review. Mandatory local tests
  + AI self-review in a separate session before the PR → waits for human
  approval (up to days, survives a restart), fixes comments →
  merge is left to the team.
- **initech** — GitHub Issues + monorepo, mandatory CI, AI review. Review in a
  new session (no implementation bias), posted on the PR → fix loop →
  green CI → auto-merge → `Closes #N` closes the issue.

## Running it here (dogfooding)

drover can work on its own repo. Keep the project config in a private
configs repo (for example `your-org/drover-configs`, with `projects/drover/`:
GitHub Issues of this repo, refinement, AI review, CI, auto-merge). The
local server reads that repo through `projects_source` (`deploy/local/server.yaml`)
with the `gh` token in `~/.drover/projects.token`, which
`scripts/local.sh up` creates; a `projects/<id>/` in this checkout (gitignored)
overrides the one from the repo.

```bash
echo 'GITHUB_TOKEN=!gh auth token' > ~/.drover/secrets/drover.env   # NAME=!cmd: the value comes from the command
chmod 600 ~/.drover/secrets/drover.env
make build && bin/drover login drover   # Claude login for this project only
scripts/local.sh up        # server + worker; dashboard http://127.0.0.1:7420
scripts/local.sh status | logs | down
scripts/local.sh up worker # worker only; uses ~/.drover/worker.yaml if it exists (remote server, e.g. Dokploy)
```

On macOS the worker runs as a launchd LaunchAgent (`com.drover.worker`,
plist in `~/Library/LaunchAgents/`): it does not die along with the terminal or the agent
session that started it, comes up at login and comes back on its own if it crashes. `up worker`
rebuilds from the checkout and restarts (the script warns if the branch is not `main`);
day to day this is not needed: the worker updates itself from the server
(see [Worker updates](#worker-updates)) and, if the binary
built here differs from the one the server distributes, auto-update
realigns it on the next heartbeat when it is idle. `down worker` removes the
agent; `restart` is a synonym for `up`. Restarting interrupts the run in progress,
which goes back to the queue and resumes from the last step. The plist's PATH is that of the shell
that ran `up`.

On Linux, use the user systemd unit at
[`deploy/local/drover-worker.service`](deploy/local/drover-worker.service)
(instructions in the file itself).

### Worker updates

The control plane is the source of the workers' version. The Docker image ships the
worker binary for `darwin/arm64`, `darwin/amd64`, `linux/amd64` and
`linux/arm64` (in `/usr/local/share/drover/workers/`; another path with
`worker_binaries_dir` in `server.yaml`, empty turns it off). At boot, the server
computes the sha256 of each one. After a deploy (Dokploy) with a new commit:

1. On heartbeat, the worker reports its OS, architecture and the sha256 of its own
   executable. If the hash differs from the server's binary for that
   OS/arch and auto-update is on, the response asks for the update. The
   comparison is by hash, so `VERSION=dev` works.
2. The worker downloads `GET /api/worker/binary/{os}/{arch}` (with its token) to
   a temp file in the executable's directory, checks the sha256 and does `chmod 755`.
3. **Draining**: it stops taking runs, inbox, closes, autopilot cycles and
   intake, but keeps the heartbeat. Then it waits for the safe point:
   no step executing and no agent slot busy. Runs stopped
   on approval, questions, CI or review do not block and keep waiting
   after the restart.
4. It swaps the file with an atomic `rename` and `exec`s itself, keeping
   the PID, which is compatible with launchd (`SuccessfulExit: false`) and systemd.
   If `exec` fails, it exits with code 75 and the supervisor brings up the new binary.

On the Workers page, each host shows one of these badges: `atualizado` (up to date), `desatualizado` (outdated),
`atualização pendente (aguardando N steps)` (update pending, waiting for N steps), `atualizando` (updating),
`falhou: <erro>` (failed: <error>), `auto-update desligado` (auto-update off) or `sem binário para <os>/<arch>` (no binary for <os>/<arch>). The
page also shows the server version. The **Atualizar agora** (Update now) button (or
`drover workers update <id>`) forces the update without waiting for the safe
point: running runs are interrupted, go back to the queue and resume
from the last step. The button also works with auto-update off.

- **Turning it off**: `auto_update: false` in `worker.yaml` or the
  dashboard/CLI setting (`drover workers <id> --set auto_update=false`).
- **Failures** (hash mismatch, no write permission on the executable's
  directory, download): the current binary is left intact and the worker retries
  after 1, 5 and 15 min. After 3 failures for the same binary, it stops until the
  server distributes another (or until an "Atualizar agora" (Update now)). The state lives in
  `<data_dir>/update.json`.
- The executable's directory must be writable by the worker's user
  (`~/bin`, the checkout's `bin/`).
- The download requires the worker token and the hash comes over the same channel: this
  protects against corruption, but not against a compromised server (which already
  runs workflows on the host). Keep the server behind TLS/Tailscale.
- Old workers, without these fields, keep working and show up as
  `desatualizado` (outdated). Update them once by hand.

## Setup

```bash
make build                       # bin/drover
bin/drover version        # checks the binary's version
bin/drover token          # generate: admin + 1 per worker
```

**Control plane** (one machine reachable by the workers — use Tailscale or a
TLS proxy in front):

```bash
mkdir -p /srv/drover && cp -r examples/projects examples/server.yaml /srv/drover/
# edit projects/*/project.yaml (Jira sites, repos, hosts) and server.yaml (worker tokens)
export DROVER_ADMIN_TOKEN=...
bin/drover validate /srv/drover/projects
bin/drover server -c /srv/drover/server.yaml
```

The server alone is API-only. For the web dashboard, clone
[drover-ui](https://github.com/joaovescudero/drover-ui) and point `web_dir` in
`server.yaml` at its `web/` folder (relative paths are resolved from
`server.yaml`); then open http://127.0.0.1:7420 and paste the admin token. With
Docker, mount that folder at `/web` (see `deploy/docker/compose.yaml`) and set
`web_dir: /web`.

**Each worker host**:

```bash
cp examples/worker.yaml ~/.drover/worker.yaml       # server, name, projects
echo '<worker token>' > ~/.drover/worker.token && chmod 600 ~/.drover/worker.token

# project secrets (only on this host)
cat > ~/.drover/secrets/acme.env <<'EOF'
JIRA_EMAIL=you@company.com
JIRA_TOKEN=...            # https://id.atlassian.com/manage-profile/security/api-tokens
GITHUB_TOKEN=ghp_...      # PAT with access to the repos
EOF
chmod 600 ~/.drover/secrets/acme.env

# login for THIS company's Claude subscription (stays isolated in <data>/projects/acme/claude)
bin/drover login acme
#   or, for a headless host: bin/drover login acme --setup-token
#   and use ai.oauth_token: secret:CLAUDE_OAUTH_TOKEN

bin/drover worker -c ~/.drover/worker.yaml
```

Globex uses `BITBUCKET_EMAIL` + `BITBUCKET_TOKEN` (Atlassian API token with
repository and pull request scopes); Initech uses `GITHUB_TOKEN`.
If the repository has `.github/workflows/`, the GitHub token needs the
`workflow` scope (gh token: `gh auth refresh -h github.com -s workflow`;
fine-grained: "Workflows: write"); without it the push is refused when the branch
changes a workflow.

## Docker (VPS)

Only the **control plane** runs in a container (`Dockerfile` + `deploy/docker/`); the
workers stay outside it (they need git, gh, Claude Code and per-project logins).
Requirements: a Linux amd64/arm64 VPS with Docker Engine + compose v2 and a
checkout of this repo (the configs come from `projects/`, mounted read-only; use
`PROJECTS_DIR` in `.env` for another directory, or bring the configs from a git
repo/HTTPS archive with `projects_source` — see
[Projects from an external source](#projects-from-an-external-source); the image already has `git`
and `ssh`).

```bash
git clone https://github.com/joaovescudero/drover && cd drover/deploy/docker
cp .env.example .env && chmod 600 .env
docker compose build                                  # image drover:${VERSION:-dev}
docker compose run --rm --no-deps server token        # generate the admin token -> DROVER_ADMIN_TOKEN in .env
docker compose run --rm --no-deps server token        # 1 per worker -> DROVER_WORKER_MAC_TOKEN in .env
# another worker: `workers.<id>: osenv:DROVER_WORKER_<ID>_TOKEN` in server.yaml
# and the same variable in `environment:` in compose.yaml
docker compose run --rm --no-deps server validate /projects
docker compose up -d
docker compose ps                                     # server ... (healthy)
curl http://127.0.0.1:7420/healthz                    # ok
docker compose logs -f server                         # config errors (short token, unreadable file) show up here
```

- **Data**: SQLite + attachments in the named volume `drover-data` (`/data`);
  `docker compose down && docker compose up -d` preserves everything (only `down -v`
  deletes it). Use the VPS's local disk (SQLite on NFS/a network volume can corrupt)
  and **a single replica** (SQLite + leases do not support two servers on the same
  volume). Backup: `docker compose stop server` and copy the volume.
- **Configs**: edits to `projects/*/project.yaml` on the host are re-read within
  15s, with no restart. With `projects_source`, a push to the configs repo arrives within
  `interval` + 15s (or immediately with "Atualizar agora" (Refresh now)); the checkout lives in
  `/data/projects-source`. Token in `DROVER_PROJECTS_TOKEN` in `.env`;
  ssh key and `known_hosts` mounted in `/config` (commented example in
  `compose.yaml`). If `server.yaml` or tokens changed: `docker compose restart server`.
- **Stopping**: `docker compose stop` sends SIGTERM; the server closes SQLite
  within the `stop_grace_period` (30s).
- **Time zone** of the logs: `TZ` in `.env`.
- **Version**: `VERSION=$(git describe --tags --always) docker compose build`
  (or `make docker`); check with `docker compose run --rm --no-deps server version`.
- **Workers**: the image includes the workers' binaries, and online workers
  update themselves after the deploy (see
  [Worker updates](#worker-updates)). The image is about
  4 × 16 MB larger.

**Access.** By default the port is only published on the VPS's `127.0.0.1:7420` —
never expose 7420 on `0.0.0.0` without TLS: tokens go in the `Authorization`
header in plain text. Pick one:

- **SSH tunnel** (occasional dashboard / worker on the Mac): `ssh -N -L 7420:127.0.0.1:7420 vps`
  and use `http://127.0.0.1:7420` (dashboard and `server:` in `worker.yaml`).
- **Tailscale/WireGuard** on the host: `BIND_ADDR=<the VPS's tailnet ip>` in `.env`
  and `server: http://<tailnet-name>:7420` on the workers.
- **HTTPS with Caddy** (automatic certificate): point `DOMAIN`'s DNS at
  the VPS, set `DOMAIN=` in `.env` and `docker compose --profile tls up -d`;
  workers use `server: https://<DOMAIN>`. Port 7420 stays on localhost only.

### Dokploy

The same `compose.yaml` runs on Dokploy (Traefik does the HTTPS):

1. **Create Service → Compose**, GitHub/Git provider pointing at this repo,
   branch `main`, **Compose Path** `./deploy/docker/compose.yaml`.
2. **Environment**: `DROVER_ADMIN_TOKEN`, `DROVER_WORKER_MAC_TOKEN`
   (generate each one with `openssl rand -hex 24` or `drover token`), `TZ`,
   and `VERSION` if you want. Do not use files in `deploy/docker/workers/`:
   Dokploy re-clones the repo on every deploy and deletes what is not in git.
3. **Domains**: service `server`, port `7420`, HTTPS on (Let's Encrypt).
   Do not turn on the `tls` profile (Caddy) — Dokploy's Traefik already takes 80/443.
4. **Projects**: they come from the private configs repo (`projects_source` in
   `deploy/docker/server.yaml`, `DROVER_PROJECTS_TOKEN` in the
   Environment). Without it, the projects live in a host directory:
   `PROJECTS_DIR=/srv/drover/projects` in the Environment and copy the
   `projects/<id>/` there (re-read within 15s, no redeploy; an id that exists
   in both uses the host's). A push to the configs repo reaches the server
   on its own (see [Projects from an external source](#projects-from-an-external-source)).
5. Deploy. Data lives in the `drover-data` volume, which survives
   redeploys. Do not increase replicas (SQLite).

On the workers: `server: https://<domain>` and `token:` equal to
`DROVER_WORKER_<ID>_TOKEN`; dashboard/CLI with the admin token.

**Firewall** (OVH panel and/or ufw): open only SSH and, if using Caddy, 80/443.

```bash
sudo ufw default deny incoming && sudo ufw allow OpenSSH
sudo ufw allow 80/tcp && sudo ufw allow 443/tcp && sudo ufw allow 443/udp   # only with the tls profile
sudo ufw enable
```

Note: ports published by Docker do not go through ufw's rules — that is why
the default is to publish on `127.0.0.1`/the tailnet IP, never `0.0.0.0:7420`.

### Live stream (SSE) behind a proxy

`GET /api/stream` is an SSE stream (`text/event-stream`) authenticated with the admin
token. It delivers changes to runs (`event: run`), queues (`event: queue`) and
workers (`event: worker`). With `?run=<id>`, it also delivers that run's
events (`event: event`). Each message carries `id: <change_seq>.<event_seq>`. To
resume, the client reconnects with `Last-Event-ID` (or `?after=`) and receives
exactly what was written after that id. Without a cursor, the stream starts
"now" (`event: hello`) and the state comes from the GETs. If the cursor is too old
(changes retained for 24 h, at most 10 000), invalid or from another database, the
server sends `event: reset` and closes: the client redoes the GETs and reconnects without a
cursor. Every 25 s the server sends a `: ping` comment.

```bash
curl -N -H 'Authorization: Bearer …' https://<domain>/api/stream
curl -N -H 'Authorization: Bearer …' -H 'Last-Event-ID: 1532.88210' 'https://<domain>/api/stream?run=<id>'
```

The token goes only in the `Authorization` header (there is no `?token=`), so the browser's
`EventSource` does not work: use `fetch` reading the body.

- **nginx**: turn off buffering only on that route. The 25 s heartbeat stays
  below the default `proxy_read_timeout` (60 s), but a larger value does no harm:

  ```nginx
  location /api/stream {
      proxy_pass http://127.0.0.1:7420;
      proxy_buffering off;
      proxy_cache off;
      proxy_read_timeout 1h;
      proxy_http_version 1.1;
      proxy_set_header Connection "";
  }
  ```

  The server also sends `X-Accel-Buffering: no`, which already turns off
  nginx buffering on that response.
- **Caddy** (`tls` profile) and **Traefik** (Dokploy): work without configuration.
- **Cloudflare**: cuts idle connections at 100–125 s and sometimes ends long
  streams. Reconnecting with `Last-Event-ID` is the normal behavior and
  does not lose messages.

The dashboard opens **one** stream per tab (with `?run=<id>` while a run is
open) and closes the stream when the tab is hidden. Each tab takes one of the 6
HTTP/1.1 connections per domain of the browser; behind HTTP/2 the limit does not
apply. If the stream fails 5 times in a row, the dashboard falls back to polling every
3 s, warns next to the Refresh button and tries the stream again every minute.

## Usage

Tasks that match the tracker query become `pending` runs (or `queued` with
`intake.auto_start: true`). Each task is picked up once; re-run it from the
dashboard/CLI.

```bash
export DROVER_URL=http://127.0.0.1:7420 DROVER_TOKEN=<admin>
drover runs -s running,pending
drover run acme ACME-123 --repo api --now
drover logs <run> -f
drover approve <run> -m "ok, but use the existing client"
drover retry <run> --from checks
drover retry-failed -p acme --dry-run   # open failures; without --dry-run it retries all
drover cancel <run>
drover close <run> -m "duplicate of ACME-120" [--keep-pr]
drover autopilot <project> --status
```

Capacity: `agent_slots` limits agents running at the same time on the host;
runs waiting for CI/review/approval do not take a slot, and `intake.max_concurrent`
counts only runs actively working.

## Devices (iOS/macOS push)

The native app registers with the control plane the APNs tokens that receive push. Both
routes use the admin token (401 without it).

- `POST /api/devices`: upserts by token and answers **204**. The app calls it on
  every launch, which renews `last_seen_at` and `last_registered_at` (the
  `created_at` is preserved). Registering the same token with a different `kind`
  overwrites the row.

  ```json
  {"token": "<hex>", "platform": "ios", "environment": "sandbox",
   "bundle_id": "com.exemplo.app", "kind": "liveactivity", "run_id": "<run>"}
  ```

  - `token`: hex, up to 400 characters; stored in lowercase.
  - `platform`: `ios` | `macos`. `environment`: `sandbox` | `production`.
  - `bundle_id`: up to 255 characters of `[A-Za-z0-9.-]`.
  - `kind`: `device` (default) | `liveactivity` | `pushtostart`.
  - `run_id`: required with `kind=liveactivity` and forbidden on the others.
  - `previous_token` (optional, hex, only with `kind=liveactivity`; on the others
    **400**): the token this one replaces, when the Live Activity received a new
    token. In the same transaction the server deletes the previous one, only if it is
    `liveactivity` of the same `run_id`, and the new one inherits its `created_at`
    (basis of the 8 h limit).
  - `pushtostart`: the token is only stored. The server does **not** yet start
    Live Activities by push.
  - Responses: **400** for invalid JSON or field (the message names the field),
    **404** if a Live Activity's run does not exist and **409** if it has already
    finished.
- `DELETE /api/devices/{token}` (logout): **204**, also for a token that does not
  exist (idempotent).

Automatic cleanup (at most once an hour, in the server loop):

- tokens of any `kind` with no `last_seen_at` for more than 60 days;
- `liveactivity` tokens whose run finished (`succeeded`/`failed`/`cancelled`)
  more than 10 min ago, or whose run does not exist. The grace period lets the `end` push
  reach the Live Activity;
- when APNs answers 410, the token is deleted only if it was not registered
  again after the response's `timestamp`.

### Notifications (APNs)

The control plane sends a push (alert) to all `kind=device` tokens of the configured
`bundle_id` when a run:

| Event | When | `aps.category` | Body |
|---|---|---|---|
| `approval` | starts waiting for approval | `APPROVAL` | "Aguardando aprovação em <step>" (Waiting for approval at <step>) |
| `input` | starts waiting for answers (`ask` step) | `INPUT` | "Aguardando respostas em <step>" (Waiting for answers at <step>) |
| `failed` | ends `failed` | `RUN_STATUS` | "Falhou em <step>: <mensagem>" (Failed at <step>: <message>) |
| `succeeded` | ends `succeeded` | `RUN_STATUS` | "Concluída com sucesso" (Completed successfully) (+ PR URL) |

`cancelled` does not notify. A run that keeps waiting for the same decision does not
notify again. Payload (up to 4 KB; the error message is truncated):

```json
{"aps": {"alert": {"title": "<projeto> · <tarefa>", "body": "Aguardando aprovação em gate"},
         "sound": "default", "category": "APPROVAL"},
 "run_id": "<run>", "approval_key": "gate#1", "event": "approval"}
```

- `approval_key` only comes in `approval` and `input`. The app registers the actions
  **Aprovar** (Approve), **Pedir mudanças** (Request changes) (text becomes the comment) and **Rejeitar** (Reject) on
  `APPROVAL`; `INPUT` (the questions are answered in the app or in the dashboard) and
  `RUN_STATUS` only have **Abrir run** (Open run). The notification action sends
  `POST /api/runs/{run_id}/decision` with `{"key": "<approval_key>", ...}`; a
  second delivery of the same action gets **409** (decision already recorded or
  stale key), so it is safe to repeat.
- `apns-collapse-id` is the run's id: a run's new notification replaces the
  previous one. Approvals expire in APNs after 24h, status after 1h.
- Sandbox or production comes from the `environment` the token was registered with.

Configuration:

1. In [Apple Developer](https://developer.apple.com/account) → Certificates,
   IDs & Profiles → **Keys** → "+", check **Apple Push Notifications service
   (APNs)** and download the `AuthKey_<KEYID>.p8` key. The file can only be
   downloaded **once**; keep it.
2. The **Key ID** appears on the key's page (and in the file name); the **Team
   ID** is under Membership details (top right of the portal).
3. Copy the key to the server host with `chmod 600`.
4. In `server.yaml`:

   ```yaml
   push:
     apns:
       enabled: true
       team_id: ABCDE12345
       key_id: XYZ9876543
       key_file: AuthKey_XYZ9876543.p8   # relative to server.yaml, accepts ~/
       bundle_id: com.exemplo.drover
   ```

Without the block (or with `enabled: false`) push is off. With
`enabled: true`, a missing field or an invalid `.p8` prevents the server from starting.
APNs responses: 410 (`Unregistered`/`ExpiredToken`) and 400
(`BadDeviceToken`/`DeviceTokenNotForTopic`) delete the token; 429/5xx and network
errors retry with backoff (up to 3 times); `ExpiredProviderToken` renews the
JWT once; the other errors (e.g. `InvalidProviderToken`) become an error
report. The queue is in memory: a pending push is lost if the server restarts.

#### Live Activities (`liveactivity`)

The iPhone app can follow a run in a Live Activity (Lock Screen and
Dynamic Island; on macOS 26 it shows up mirrored in the menu bar). The
server follows the change feed, meaning every run change counts (worker
update, cancellation, expired lease, retry). For each run with `kind=liveactivity`
tokens of the configured `bundle_id`, it compares (`status`,
`current_step`, `waiting_for`) with the last state sent and only pushes if
something changed:

| `aps.event` | When | `apns-priority` | `apns-expiration` |
|---|---|---|---|
| `update` | non-terminal run (includes `queued` after an expired lease) | 10 if `waiting_for` is `approval`/`input`, otherwise 5 | now + 1 h |
| `end` | `succeeded`/`failed`/`cancelled`, with `dismissal-date` = now + 30 min | 10 | now + 8 h |
| `end` | token older than 7 h 50 min (current state, `dismissal-date` = now); the token is deleted | 10 | now + 8 h |

Headers: `apns-push-type: liveactivity` and
`apns-topic: <bundle_id>.push-type.liveactivity`. Priority 5 does not spend the
activity's update budget; 10 is reserved for approval and end, which are
rare. Right after a `liveactivity` token is registered, the server sends an
`update` with the current state to that token. The Live Activity carries no alert:
the approval alert comes from the `kind=device` push.

```json
{"aps": {"timestamp": 1700000100, "event": "update",
         "content-state": {"step": "implement", "status": "running", "waiting_for": "approval",
                           "started_at": 1700000000, "message": "…"}}}
```

- `timestamp`, `started_at` and `dismissal-date` are Unix seconds (integers).
  `started_at` is the run's `created_at`, so the time includes time in the queue.
- The `content-state` keys are exactly the `CodingKeys` of the app's
  `RunActivityContent`. If they are not, iOS silently drops the push.
  `internal/push/testdata/liveactivity_*.json` is the shared golden: the Go
  test compares the payload against it and, in drover-ui, `swift test` decodes
  the copy in `apple/Packages/ControlPanelKit/Tests/LiveActivitySupportTests/Fixtures`
  (`make check-fixtures` there checks both copies match).
- Up to 4 KB: `message` is cut to ~200 bytes and, if it still does not fit, `message` and
  then `step` are truncated with "…". No tokens or URLs in the payload.
- ActivityKit's 8 h limit: every minute, the server loop ends the
  tokens with `created_at` older than 7 h 50 min. A token swap with
  `previous_token` inherits the `created_at`.
- The last state sent is kept in memory. After a restart, the first
  change of each run may resend an identical `update`, which causes no
  problem.
- Same queue, retries and token cleanup (410/400) as the alerts. Without
  `push.apns` enabled, nothing is sent or ended.

## Sub-task queues

An umbrella task becomes a **queue**: its sub-tasks run on their own,
in the order given by the tracker's dependencies. A sub-task only starts when
all the ones blocking it are **done**, meaning the run succeeded (PR
merged) or the issue was closed.

- **The order lives in the tracker.** On GitHub it comes from sub-issues plus
  "blocked by" dependencies. On Jira it comes from children (`parent = KEY`) plus
  "is blocked by" links. A dependency created by hand counts the same. On every intake
  poll, the worker that owns the tracker re-reads the parent, and the server adjusts the queue.
- **The server owns the state.** The state machine (`internal/queue`) is the
  only way to change a queue. A transition that makes no sense is refused,
  and every change is recorded in the history (`queue_events`).
  - Queue: `proposed → active ⇄ paused`, `active ⇄ stalled`, then `done` or
    `cancelled`.
  - Item: `waiting → ready → running → done`, `running → failed → running`
    (retry), plus `held`, `skipped` and `removed`.
- **Invariants:**
  - An item only starts with all blockers `done` or `skipped`.
  - Each item has at most one active run (a run opened by hand is adopted).
  - A circular dependency prevents approval.
  - A change in the tracker does not touch an item already started.
  - Closing the failed run does **not** release the dependents. Only "Pular" (Skip) releases.
- **How a queue is born:**
  - **By the agent:** in `implement`, it creates the sub-issues and the "blocked by" and
    answers `"no_code": true, "queue": true`. The `queue.propose` step checks
    in the tracker (requires sub-tasks and refuses a cycle) and opens the queue as
    `proposed`.
  - **Adopting a task that already exists:**
    `drover queue adopt <project> <task>`.
- **Approve once.** The queue shows up in "Precisa de você" (Needs you), on the dashboard and in
  `Filas` (Queues). Once approved, the server creates the runs for the free items,
  which respect `intake.max_concurrent`. Intake does not pick up a task from an
  open queue. When the queue gets stuck (`stalled`), it asks for you again: retry the run
  or skip the item.
- **`queues.hold_labels`** (`project.yaml`) holds the items with those
  labels (e.g. `needs-info`) until the label is removed.

```yaml
# workflow.yaml
  - id: implement
    type: agent
    with: { prompt_file: prompts/implement.md, output: json }
    on_no_code: queue
  - id: queue
    type: queue.propose
    when: "{{if .Steps.implement.queue}}true{{end}}"
    next: no_code
```

```
drover queues [-p initech] [--all]
drover queue adopt initech 2135
drover queue <id>                       # state, items, blockers, history
drover queue approve|pause|resume|cancel <id> [-m reason]
drover queue skip <id> <item> [-m reason]
```

## Closing failed runs

A `failed` run keeps asking for attention (overview, the `falharam` (failed) counter, the
"Falhas" (Failures) tab) until someone retries or **closes the failure**: in the failure's panel,
**Fechar falha** (Close failure) asks for an optional reason and the "Fechar o PR" (Close the PR) checkbox (checked
when there is a PR) and shows what will happen before you confirm.

- **Immediately** (without depending on a worker): the run stays `failed`, gets
  `closed_at`, leaves the attention areas and goes to the "Fechadas" (Closed) tab
  (and "Todas" (All)). The `closed by operator` event records the reason.
- **Then**, a worker of the project (the one that has the secrets):
  1. comments on the task (`Run <id> do drover falhou em <etapa> e foi
     fechada pelo operador.` (Run <id> of drover failed at <step> and was closed by the operator.), reason, redacted error and PR link);
  2. applies the logical `closed` transition, if configured in
     `tracker.transitions` (without it, only the comment);
  3. if requested and the PR is still open, comments on the PR and closes it (GitHub:
     `closed`; Bitbucket: `declined`). A PR already closed/merged is not touched.

```yaml
tracker:
  transitions:
    closed: "Won't Do"                     # Jira
    # closed: "close,-label:in-progress"   # GitHub Issues
```

Each write follows `external_writes` (`task_comments`, `task_status`,
`pr_comments`): whatever is blocked becomes a note in "🔒 Mantido interno" (Kept internal).
Closing the PR follows the open/merge rule (always allowed), but only
happens when the operator asks. An internal task (`IN-xxxx`) or tracker `none`
with no PR: nothing external to do (`sem escrita externa` (no external write)).

The state of the external part shows up on the run (`atualizando tracker…` (updating tracker…),
`tracker atualizado` (tracker updated), `sem escrita externa` (no external write) or the error). If a call to the
tracker/code host fails, the run stays closed and **Tentar de novo no
tracker** (Retry on the tracker) (or `close` again via the CLI/API) redoes only the external part.
"Tentar de novo" (Retry) (the run's retry) is still available and puts the run back to normal,
without undoing what was written to the tracker.

CLI: `drover close <run> [-m reason] [--keep-pr]`. API: `POST
/api/runs/{id}/close` with an optional body `{"comment": "reason",
"close_pr": true}` (`close_pr` default: `true` when the run has a PR). Answers
204; 404 for a nonexistent run; 409 `run not failed` or `run already closed`
(except when the external part failed: then it redoes only that).

## Development

```bash
make test       # unit + engine e2e (real git, VCS/agent fakes) + server↔worker e2e
make validate
make release    # darwin/linux amd64/arm64 binaries
make docker     # control plane image (drover:<version>)
```

Code: `internal/engine` (workflow), `internal/vcs` (GitHub, Bitbucket),
`internal/tracker` (Jira, GitHub Issues), `internal/agent` (Claude Code, generic
CLI), `internal/workspace` (isolation, git), `internal/server`,
`internal/worker`, `internal/store` (SQLite).

### User interfaces

The web dashboard and the iOS/macOS app are developed in
[drover-ui](https://github.com/joaovescudero/drover-ui). When you change an API
the UIs use, update them there too.

## Contributing

Issues and pull requests are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md).
To report a vulnerability, follow [SECURITY.md](SECURITY.md) instead of opening a public issue.

## License

[MIT](LICENSE)
