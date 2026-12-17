# Autopilot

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
(sum of the project's `total_cost_usd` over the last 24h; if that spend cannot be read, the budget
holds). With neither, the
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

The overrides are the project's `autopilot.*` settings (the same ones `drover projects`
edits, see below): they take effect on the next check (no restart), survive restarts
and win over the YAML; the dashboard shows the origin of each limit. "Rodar agora" (Run now) skips only the `idle_interval` — locks and pause remain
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

- `os` (the worker's GOOS: `darwin`, `linux`…) and `hosts` (worker id: a key of `workers` in `server.yaml`)
  limit where the check applies; empty = all. On a worker outside them the step runs
  without the check — use this in projects with workers of different OSes. To
  require the whole task to run on one OS, use the `os:` label (see
  [Operating system per task](../README.md#operating-system-per-task)).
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
    # hosts: [linux-1]            # optional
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
  `HOME` with `isolation.home: project`, the default).
- With `check`: `run` only when the check fails, and the check must pass afterwards.
  Changing the version in the check and in the run updates all workers on the next run.
- Without `check`: `run` runs once per worker and per entry content
  (marker in `<data>/projects/<id>/host_setup/`); editing `run` runs it again.
- Simultaneous runs install only once (lock by `name` on the worker).
- A failure is **environment**: the run stops at the first step, with no `fix_tests` or
  bug issue; fix it and use retry.
- `os` must be an exact GOOS and `hosts` `*` or a worker from `server.yaml` (not `name` in `worker.yaml`).
- `run` has no sudo: install into `HOME` (`~/bin`, `~/.local/bin`, both on the
  steps' `PATH` with `isolation.home: project`, the default); system
  packages belong in the host's provisioning (your image, cloud-init or config management).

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
  `intake.*` (enabled, interval, max_concurrent, auto_start; `max_concurrent` 1-50 and
  `interval` >= 30s are checked in `project.yaml` and in overrides),
  `ingest.enabled|start_run|review_spec`, `autopilot.enabled` and limits,
  `external_writes` (the whole block), the project's skills and MCP servers.
- Outside the panel: tracker, repos, secrets, workflows and prompts (on disk
  or in the [external source](project-sources.md#projects-from-an-external-source): a push to the configs repo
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
- The Autopilot page edits these same `autopilot.*` settings: there is one value.

```bash
drover projects                                  # OVERRIDES column
drover projects initech                             # project.yaml / override / effective
drover projects initech --set intake.max_concurrent=1 --set ai.model=sonnet
drover projects initech --set hosts=mac,linux --set autopilot.enabled=false
drover projects initech --set ai.model=yaml         # "yaml" removes the override
drover projects initech --json > s.json && drover projects initech --apply s.json
drover projects initech --reset                     # everything back to project.yaml
```

#### External skill sources

Besides inline skills (name, description and the `SKILL.md` body), a skill
entry (project or host) can come from outside, with `source` in place of
`body`. In the dashboard, pick **Command** or **Git** in the skill editor; in
the CLI, use `--json` / `--apply`:

```json
{"skills": [
  {"name": "frontend", "source": {"type": "command",
    "run": "npx -y skills add vercel-labs/agent-skills --skill frontend-design -a claude-code -y",
    "timeout": "5m"}},
  {"name": "team", "description": "team skills", "source": {"type": "git",
    "url": "https://github.com/org/skills.git", "ref": "v1.2.0", "path": "skills"}}
]}
```

- With `source`, `name` is the entry's label (enable/disable, cache) and
  `description` is just a note. One entry can install **several** skills,
  named after the directories the source produced, with the description from
  each `SKILL.md` frontmatter (`name` and `description` are required). Scripts
  and references next to the `SKILL.md` come along.
- `command`: runs on the worker, without sudo, in an empty temporary
  directory, with a temporary `HOME` and the rest of the environment the same
  as the steps'. It installs whatever shows up in `.claude/skills/*/` of that
  directory or of the `HOME` (`-g`). Nothing is written to the real `HOME` or
  the project's. Timeout between 10s and 30m (default 5m).
- `git`: a public repository (https) or one with ssh already set up on the
  host; no managed auth. `ref` is a branch or tag (default `main`); `path` is
  a skill (has a `SKILL.md`) or a directory of skills (subdirectories with a
  `SKILL.md`).
- **Cache**: the result stays on the worker in
  `<data>/projects/<id>/skills-src/<hash>/` (host skills in
  `<data>/host-skills-src/`) and is fetched again only when `type`, `run`,
  `url`, `ref` or `path` change. There is no periodic refresh: **pin the
  version** (`owner/repo#v1.2.0` in `skills add`, `ref: v1.2.0` in git).
  Concurrent runs fetch only once; caches of removed entries are deleted after
  1h unused.
- **Failure** (exit ≠ 0, timeout, no `SKILL.md`, frontmatter without
  `name`/`description`, a directory name outside `^[a-z0-9][a-z0-9-]{0,63}$`,
  more than 20 MB) without a valid cache is an **environment** failure, like
  `host_setup`: the run stops at its first step with the entry and the tail of
  the output (secrets redacted); fix it and retry. Symlinks inside skills are
  not copied.
- Precedence and management are the same as for inline skills: the project's
  wins over the host's; between entries of the same owner the first in the
  list wins (with a warning in the run log); a skill installed by hand with
  the same name is left alone; disabling or removing the entry removes its
  skills on the next run.
- **Risk**: the command is arbitrary code run on the worker from the
  dashboard, like a stdio MCP. Only dashboard admins should configure it.
- `npx`/`node` (or `git`) do not ship with the worker. Install them with
  [`host_setup`](#host-dependencies-host_setup) and, if they are not on the
  worker's `PATH`, point to them in the command: `$DROVER_HOST_HOME` is the
  steps' `HOME` (where `host_setup` installs).

```yaml
host_setup:
  - name: node
    os: [linux]
    check: '"$HOME/.local/node/bin/node" --version | grep -q "^v22\."'
    run: |
      set -euo pipefail
      v=22.12.0; a=$(uname -m); [ "$a" = x86_64 ] && a=x64; [ "$a" = aarch64 ] && a=arm64
      t=$(mktemp -d); trap 'rm -rf "$t"' EXIT
      curl -fsSL "https://nodejs.org/dist/v$v/node-v$v-linux-$a.tar.xz" | tar xJ -C "$t"
      rm -rf "$HOME/.local/node" && mkdir -p "$HOME/.local" && mv "$t/node-v$v-linux-$a" "$HOME/.local/node"
```

```json
{"name": "frontend", "source": {"type": "command",
  "run": "PATH=\"$DROVER_HOST_HOME/.local/node/bin:$PATH\" npx -y skills add vercel-labs/agent-skills#v1.0.0 --skill frontend-design -a claude-code -y"}}
```

- The `skills` CLI may install a copy in `.agents/skills` and a link in
  `.claude/skills`: links pointing inside the temporary directory are accepted
  (or use `--copy`).
- Old workers ignore `source`: update server and workers together.
