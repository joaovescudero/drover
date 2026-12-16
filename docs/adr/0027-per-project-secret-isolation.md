# 27. Per-project, host-local secrets and isolated environments

- Status: accepted
- Date: 2026-12-15

## Context

One worker host runs agents for several companies and projects, each with its own
Claude subscription or API key and its own secrets. Workers run on customer or
developer hosts and talk to a shared control plane. Credentials must not cross
projects, reach the control plane, or land in checkouts, bundles or logs.

## Decision

Where secrets live:

- Project secrets live only on worker hosts, in `<data>/secrets/<project>.env`
  (0600, enforced by `secrets.Load`). The server never holds them.
- Project config stores only references (`secret:NAME`, `file:`, `osenv:`,
  `NAME=!command`). A `secrets.Resolver` resolves them for exactly one
  project, on the worker. `config.LoadBundle` never ships `.env` files or
  dotfiles.
- `resolveTokens` on the server rejects tokens shorter than 16 characters,
  worker tokens shared between workers and a worker token equal to
  `admin_token`, and never prints resolved values.

Process environments:

- `workspace.NewEnv` builds subprocess environments from scratch: only
  `baseEnv`, `isolation.pass_env` and that project's secrets reach them.
  `baseEnv` excludes `SSH_AUTH_SOCK`: an agent with the host's SSH agent can
  sign in to every server that key reaches. Clones use https and askpass, so
  drover itself does not need it.
- `isolation.home` defaults to `project`: `HOME` is
  `<data>/projects/<id>/home`, with its `bin` and `.local/bin` first on
  `PATH`, so agents do not read the worker user's dotfiles (`~/.ssh`,
  `~/.config/gh`, cloud CLIs). `real` is opt-in.
- `agent.New` unsets `ANTHROPIC_API_KEY`, `CLAUDE_CODE_OAUTH_TOKEN` and
  `DROVER_GIT_PASS` from the inherited environment and sets only the project's
  own, with a per-project `CLAUDE_CONFIG_DIR`, so `claude /login` (and
  `drover login`) is per subscription.
- Git gets credentials through `GIT_ASKPASS` pointing at the drover binary
  itself (detected in `main` through `DROVER_ASKPASS=1`), so tokens never touch
  disk, remotes or git config.
- `ClaudeCode.Run` passes the prompt on stdin: no argv limit, and it does not
  show in `ps`.
- `writeMCPConfig` writes a 0600 file per workspace. It expands `${VAR}` only
  in `command`, `args` and `url` (unknown variables are left for Claude Code),
  never in `env` or `headers`, which hold resolved secrets.
- `projectSecrets` loads only the project's secrets file, for tracker and VCS
  paths that start no subprocess (intake, task creation, close), so a missing
  `secret_env` entry does not break them. `projectDeps` still fails on it for
  subprocess environments.

Worker boundary:

- The worker only connects outbound to the control plane; it opens no ports.
- Its identity comes from its token; `Config.Name` is informational.

## Consequences

- Agents cannot see the host's or other projects' credentials.
- Adding environment passthrough or a shared credential store weakens
  isolation. Moving prompts to argv or expanding variables in MCP `env` or
  `headers` would expose secrets.
- Tracker-only code must use `projectSecrets`, not `projectDeps`.
