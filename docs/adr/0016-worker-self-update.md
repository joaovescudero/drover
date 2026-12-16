# 16. Worker self-update

- Status: accepted
- Date: 2026-12-15

## Context

Workers run under launchd or systemd on many hosts. They must pick up the binary
the control plane distributes without losing runs, without looping on a broken
build, and without the server serving arbitrary files.

## Decision

Server:

- `loadBinaries` hashes the worker binaries once at boot; the image files do
  not change while the server runs. `hWorkerBinary` serves only indexed
  os/arch pairs, never a path derived from the request.
- `updateFor` offers nothing to a worker that does not report `BinarySHA256`
  (`decorateUpdate` shows it as outdated), and keeps a consumed force alive
  while the worker installs that same target.
- `hForceUpdate` installs on the next heartbeat even with `auto_update` off.
  `WorkerUpdate.Force` skips the safe point: executing runs are interrupted
  and resume after the restart.
- `UpdateStatus.RetryAt` zero means no more attempts for that `Target`.

Worker (`updater`):

- Downloads the binary to a temp file in the executable's own directory (same
  filesystem, so `rename` is atomic) and verifies the sha256.
- Drains, and waits for `w.workload().pending()` to reach zero unless forced.
- Counts the attempt and persists it in `update.json` before the exec, with
  backoff and `updateMaxAttempts`, so a broken build cannot loop.
- Calls `procgroup.KillPending`, renames over the executable and
  `syscall.Exec`s itself. The PID stays the same, so the supervisor keeps
  tracking it. Pending SIGKILL escalation timers do not survive `exec(2)`,
  hence `KillPending` first. A failed exec exits non-zero (`exitUpdateExec`)
  so the supervisor restarts the worker.
- Runs stay leased to this host and resume after the restart; `Worker.Run`
  waits for an apply in progress.
- `invalidBundleMsg` reads the update offer from the heartbeat, not from the
  `updater`, which forgets it when `auto_update` is off.
- Paths are symlink-resolved (macOS `/var` is `/private/var`).

## Consequences

- Updating needs write permission on the executable's directory.
- Tests must use symlink-resolved temp dirs.
- Callers that re-exec the process must call `KillPending` first.
