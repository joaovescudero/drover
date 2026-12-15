# 17. Worker run execution, process groups and host resources

- Status: accepted
- Date: 2026-12-15

## Context

A worker host runs many runs at once, though most of their time is spent waiting
on CI or people. Agent steps spawn process trees (test runners, background
`cmd &` children) that ignore SIGTERM or hold output pipes. Run directories
contain read-only trees (Go module caches are 0555) and may be retried on the
same host. macOS sleep breaks container networks. The Workers page shows each
host's CPU and memory, read with standard OS tools only.

## Decision

Processes:

- `procgroup.Configure` puts each command in its own process group. Cancel
  sends SIGTERM to the group, then SIGKILL to the group after `grace`, because
  Go's `WaitDelay` expiry kills only the leader. `WaitDelay = grace` makes
  `Wait` return even if survivors still hold the pipes.
- Pending escalations are tracked so `KillPending` can run them before a
  self-update ([ADR 16](0016-worker-self-update.md)).
- Non-unix builds only kill the leader.

Workspaces:

- `discardWorkspace` removes the workspace and attachments of succeeded and
  cancelled runs before `finalize`. Failed runs keep theirs for a retry.
  Cleanup errors never change the run's outcome.
- `Layout.DiscardRun` atomically renames the run directory to `.trash-*`
  inside `Workspaces`, so a retry never sees a half-deleted checkout.
  `RemoveTree` deletes it, making directories writable and retrying when
  `os.RemoveAll` fails. `PurgeTrash` removes leftovers after a crash.

Host:

- `keepAwake` holds `caffeinate -w <pid>` only while runs execute, so it dies
  with the worker.
- Auxiliary prompts (such as ingest titles) use the `haiku` model only for the
  claude-code provider, since `haiku` is a claude-code alias.
- On macOS `readHost` runs `top -l 2` and parses the last sample
  (`parseTopCPU`), because the first covers the time since boot.
  `parseVMStat` reports used memory the way Activity Monitor does: anonymous
  minus purgeable, plus wired and compressed.
- On Linux `parseProcStat` counts idle as idle + iowait and stops before the
  guest columns, which are already included in user time. CPU % is the busy
  share between two samples.

## Consequences

- Failed runs use disk until they are retried or closed.
- Host numbers match Activity Monitor and `top`.
- Tests use an `sh -c` wrapper to verify that the whole group is killed.
