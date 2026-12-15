# Running drover locally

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
scripts/local.sh up worker # worker only; uses ~/.drover/worker.yaml if it exists (remote control plane)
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
[`deploy/local/drover-worker.service`](../deploy/local/drover-worker.service)
(instructions in the file itself).

### Worker updates

The control plane is the source of the workers' version. The Docker image ships the
worker binary for `darwin/arm64`, `darwin/amd64`, `linux/amd64` and
`linux/arm64` (in `/usr/local/share/drover/workers/`; another path with
`worker_binaries_dir` in `server.yaml`, empty turns it off). At boot, the server
computes the sha256 of each one. After you deploy a new server build:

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
