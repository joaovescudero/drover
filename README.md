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
native iOS/macOS app. Both talk to the REST API described here.

## Quickstart

One machine running both the control plane and a worker, working on a GitHub
repo through GitHub Issues. You need Go, git, the
[GitHub CLI](https://cli.github.com) and
[Claude Code](https://docs.anthropic.com/en/docs/claude-code) with a Claude
subscription or an API key.

1. Build and create the tokens:

   ```bash
   make build                                   # bin/drover
   mkdir -p ~/drover/projects ~/.drover/secrets && chmod 700 ~/.drover ~/.drover/secrets
   bin/drover token > ~/.drover/admin.token     # for the API and the CLI
   bin/drover token > ~/.drover/worker.token    # for the worker
   chmod 600 ~/.drover/*.token
   ```

2. Start from the GitHub Issues example and point it at your repo:

   ```bash
   cp -r examples/projects/initech ~/drover/projects/myapp
   ```

   In `~/drover/projects/myapp/project.yaml`, set `id: myapp`, a `name`, `hosts: [local]`,
   and your `owner`/`repo` in both `tracker` and `repos` (plus `setup` and
   `commands` for your stack). Then check it:
   `bin/drover validate ~/drover/projects`.

3. Write `~/drover/server.yaml`:

   ```yaml
   listen: 127.0.0.1:7420
   data_dir: ./data
   projects_dir: ./projects
   admin_token: file:~/.drover/admin.token
   workers:
     local: file:~/.drover/worker.token
   ```

   and `~/.drover/worker.yaml`:

   ```yaml
   server: http://127.0.0.1:7420
   token: file:~/.drover/worker.token
   name: local
   data_dir: ~/.drover
   ```

4. Give the project its secrets and its own Claude login (both stay on the
   worker host):

   ```bash
   echo "GITHUB_TOKEN=$(gh auth token)" > ~/.drover/secrets/myapp.env
   chmod 600 ~/.drover/secrets/myapp.env
   bin/drover login myapp
   ```

5. Run both roles (two terminals):

   ```bash
   bin/drover server -c ~/drover/server.yaml
   bin/drover worker -c ~/.drover/worker.yaml
   ```

6. Open an issue in your repo, assign it to yourself and add the `ai-agent`
   label. The worker picks it up, refines it (and may ask you questions), then
   implements, opens the PR, handles review and CI, and merges. Follow it with
   `DROVER_URL=http://127.0.0.1:7420 DROVER_TOKEN=$(cat ~/.drover/admin.token) bin/drover runs`,
   or with the web dashboard from [drover-ui](https://github.com/joaovescudero/drover-ui).

For more hosts, Jira, Bitbucket and the full configuration, see [Setup](docs/setup.md).

## Security

drover runs AI agents that read untrusted text (issues, comments, PR reviews)
and act with real credentials: they push code, open PRs and can merge them.
Before pointing it at a repo you care about:

- Give each project the narrowest tokens that work: fine-grained PATs scoped
  to the project's repos, and no org-admin scopes.
- Turn on branch protection with required CI and reviews in the target repos,
  so the agent's merge goes through the same gates as a human's.
- Keep the control plane private: bind it to `127.0.0.1` or put it behind
  Tailscale or a TLS proxy, and keep the admin and worker tokens secret.
- Treat prompt injection as possible: anyone who can write in the tracker can
  steer the agent. Restrict who can trigger runs (assignee, labels) and use
  `external_writes` to limit what drover writes back.
- Run workers on hosts (or OS users) dedicated to drover, one per project for
  the strongest isolation.

To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Documentation

- [Setup](docs/setup.md): control plane, workers, secrets and logins
- [Workflows](docs/workflow.md): steps, the example projects, base branches
- [Refinement](docs/refinement.md): how a task becomes a spec, and what goes to the tracker
- [Inbox](docs/inbox.md): turning briefings into tasks
- [Sub-task queues](docs/queues.md)
- [Autopilot](docs/autopilot.md): the continuous improvement loop, host health and dependencies
- [Error reports](docs/error-reports.md): drover's own failures become issues
- [Architecture decisions](docs/adr/README.md): the non-obvious decisions behind the code
- [Usage and costs](docs/usage-and-costs.md): quotas, budgets, subscription pings
- [Project configs from an external source](docs/project-sources.md)
- [Closing failed runs](docs/closing-runs.md)
- [CLI](docs/cli.md)
- [Docker](docs/docker.md): running the control plane on a VPS
- [Running drover locally](docs/running-locally.md) and worker updates
- [Devices and push notifications](docs/push-notifications.md)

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
| Environment | Subprocess env built from scratch (PATH, LANG, …) + the project's `env`/`secret_env` (`"NAME?"` in `secret_env`: only when the host's secrets have the key). Nothing else leaks: the SSH agent (`SSH_AUTH_SOCK`) and other host variables only pass with `isolation.pass_env`. |
| Git | Per-project `GIT_CONFIG_GLOBAL` (its own author), credential via in-memory askpass — the token is never on disk, in the remote or in the config. The agent does not receive the token. |
| Disk | `<data>/projects/<id>/` (0700): workspaces, claude login, gitconfig, tmp and `$HOME` (`isolation.home: project`, the default: agents and steps don't see the worker user's `~/.ssh`, `~/.config/gh`, `~/.aws`…; `~/bin` and `~/.local/bin` of that home go first on `PATH`). `home: real` shares the worker's `HOME`, e.g. for macOS tasks that need Xcode's `~/Library`. The workspace and attachments of a `succeeded`/`cancelled` run are deleted when it ends (`cleanup_workspaces`, default `true`). |
| Process | Optional: one worker per project (its own token and OS user) via `projects:` in worker.yaml. |
| Hosts | `hosts:` in project.yaml restricts which workers receive the project. |
| Operating system | An `os:macos` / `os:linux` label on the task restricts which workers (among those in `hosts:`) run it. |

None of this is a security boundary: the agent runs as the worker's OS user and
can still open any file that user can read by absolute path, including other
projects' secrets. For a hard limit, run one worker per project under its own OS
user, and turn on Claude Code's own sandbox for the agent's shell commands
(Linux needs `bubblewrap` and `socat` on the host):

```yaml
ai:
  extra_args:
    - --settings
    - '{"sandbox":{"enabled":true,"failIfUnavailable":true,"allowUnsandboxedCommands":false,"network":{"allowedDomains":["github.com","*.githubusercontent.com","registry.npmjs.org"]}}}'
```

`failIfUnavailable` makes the agent fail instead of silently running
unsandboxed when the sandbox can't start. Outside `allowedDomains` the agent's
commands have no network, so list the registries your builds need.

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
  [Worker updates](docs/running-locally.md#worker-updates)) along with the server. Old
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

## Development

```bash
make test       # unit + engine e2e (real git, VCS/agent fakes) + server↔worker e2e
make validate
make release    # darwin/linux amd64/arm64 binaries
make docker     # control plane image (drover:<version>)
```

Releases are automated: PR titles follow [Conventional Commits](https://www.conventionalcommits.org/)
and [release-please](https://github.com/googleapis/release-please) turns them into
version bumps, `CHANGELOG.md` and GitHub releases with the binaries attached. See
[CONTRIBUTING.md](CONTRIBUTING.md#commit-messages-and-releases).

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
