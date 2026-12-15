#!/usr/bin/env bash
# Run control plane + worker on this machine, in the background.
#   scripts/local.sh up|restart|down|status|logs [server|worker]
# With a role only that process is touched (e.g. `up worker` when the
# control plane runs elsewhere, like Dokploy).
#
# On macOS the worker runs as a launchd agent (com.drover.worker):
# it survives the terminal or agent session that started it, starts at login
# and is brought back if it crashes. `up worker` rebuilds from this checkout
# and restarts it. Updates otherwise come from the control plane: with
# auto_update on (default) the worker replaces bin/drover with the
# server's build on the next heartbeat after it goes idle, so a build from a
# checkout that differs from the server's is realigned on its own (README
# "Atualização dos workers"). The server keeps using nohup.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
HOME_DIR="$HOME/.drover"
BIN="$ROOT/bin/drover"
LOGS="$HOME_DIR/logs"
mkdir -p "$HOME_DIR/secrets" "$LOGS"
chmod 700 "$HOME_DIR" "$HOME_DIR/secrets"

LABEL=com.drover.worker
PLIST="$HOME/Library/LaunchAgents/$LABEL.plist"
DOMAIN="gui/$(id -u)"
use_launchd() { [ "$(uname -s)" = Darwin ]; }

token() { [ -s "$1" ] || { "$BIN" token > "$1"; chmod 600 "$1"; }; }
pidof_role() { cat "$HOME_DIR/$1.pid" 2>/dev/null || true; }
alive() { local p; p=$(pidof_role "$1"); [ -n "$p" ] && kill -0 "$p" 2>/dev/null; }

start() {
  local role=$1 cfg=$2
  if alive "$role"; then echo "$role already running (pid $(pidof_role "$role"))"; return; fi
  nohup "$BIN" "$role" -c "$cfg" >>"$LOGS/$role.log" 2>&1 &
  echo $! > "$HOME_DIR/$role.pid"
  echo "$role started (pid $!) — log $LOGS/$role.log"
}

stop() {
  local role=$1
  if alive "$role"; then kill "$(pidof_role "$role")" && echo "$role stopped"; fi
  rm -f "$HOME_DIR/$role.pid"
}

# ---- worker under launchd (macOS)

agent_loaded() { launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; }
agent_pid() { { launchctl print "$DOMAIN/$LABEL" 2>/dev/null || true; } | awk '$1 == "pid" && $2 == "=" {print $3; exit}'; }

# write_plist uses the caller's PATH so the worker finds git, gh, claude,
# pnpm, docker... (launchd starts jobs with a minimal PATH).
write_plist() {
  local cfg=$1
  mkdir -p "$(dirname "$PLIST")"
  python3 -I - "$PLIST" "$BIN" "$cfg" "$PATH" "$HOME" "$LOGS/worker.log" <<'EOF'
import plistlib, sys
plist, binary, cfg, path, home, log = sys.argv[1:7]
with open(plist, "wb") as f:
    plistlib.dump({
        "Label": "com.drover.worker",
        "ProgramArguments": [binary, "worker", "-c", cfg],
        "WorkingDirectory": home,
        "EnvironmentVariables": {"PATH": path, "HOME": home, "LANG": "en_US.UTF-8"},
        "RunAtLoad": True,
        "KeepAlive": {"SuccessfulExit": False},  # restart after crashes/kills, not after a clean stop
        "ThrottleInterval": 30,
        "ProcessType": "Standard",
        "StandardOutPath": log,
        "StandardErrorPath": log,
    }, f)
EOF
}

agent_up() {
  local cfg=$1
  # A worker started by an older version of this script (nohup) would run
  # next to the launchd one.
  if [ "$(pidof_role worker)" != "$(agent_pid)" ]; then stop worker; fi
  write_plist "$cfg"
  if agent_loaded; then
    # Reload so plist changes apply, then start with the freshly built binary.
    launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
    for _ in $(seq 1 30); do agent_loaded || break; sleep 1; done
  fi
  launchctl bootstrap "$DOMAIN" "$PLIST"
  sleep 1
  local p; p=$(agent_pid)
  [ -n "$p" ] && echo "$p" > "$HOME_DIR/worker.pid"
  echo "worker started under launchd ($LABEL, pid ${p:-?}) — log $LOGS/worker.log"
}

agent_down() {
  if agent_loaded; then launchctl bootout "$DOMAIN/$LABEL" && echo "worker stopped"; fi
  rm -f "$PLIST" "$HOME_DIR/worker.pid"
  stop worker
}

agent_status() {
  local p; p=$(agent_pid)
  if [ -n "$p" ]; then echo "worker: running under launchd (pid $p)"
  elif agent_loaded; then echo "worker: loaded in launchd but not running (see $LOGS/worker.log)"
  elif alive worker; then echo "worker: running outside launchd (pid $(pidof_role worker)); \`$0 up worker\` moves it to launchd"
  else echo "worker: stopped"; fi
}

# ----

ROLES="server worker"
case "${2:-}" in
  "") ;;
  server|worker) ROLES=$2 ;;
  *) echo "usage: $0 up|restart|down|status|logs [server|worker]"; exit 2 ;;
esac
has() { [[ " $ROLES " == *" $1 "* ]]; }

up() {
  local branch; branch=$(git -C "$ROOT" branch --show-current 2>/dev/null || true)
  [ -n "$branch" ] && [ "$branch" != main ] && echo "note: building from branch '$branch', not main"
  (cd "$ROOT" && make build >/dev/null)
  if has server; then
    token "$HOME_DIR/admin.token"
    token "$HOME_DIR/worker.token"
    # projects_source (deploy/local/server.yaml) reads the configs repo with this token
    [ -s "$HOME_DIR/projects.token" ] || { (umask 077; gh auth token > "$HOME_DIR/projects.token"); }
    [ -d "$ROOT/projects" ] && "$BIN" validate "$ROOT/projects"
    start server "$ROOT/deploy/local/server.yaml"
    sleep 1
  fi
  if has worker; then
    [ -s "$HOME_DIR/worker.token" ] || { echo "missing $HOME_DIR/worker.token (copy the worker token from the server)"; exit 1; }
    wcfg="$ROOT/deploy/local/worker.yaml"
    [ -f "$HOME_DIR/worker.yaml" ] && wcfg="$HOME_DIR/worker.yaml"
    if use_launchd; then agent_up "$wcfg"; else start worker "$wcfg"; fi
  fi
  if has server; then
    echo
    echo "dashboard: http://127.0.0.1:7420  (admin token: $HOME_DIR/admin.token)"
    echo "CLI:       export DROVER_TOKEN=\$(cat $HOME_DIR/admin.token)"
  fi
}

down() {
  for r in worker server; do
    has "$r" || continue
    if [ "$r" = worker ] && use_launchd; then agent_down; else stop "$r"; fi
  done
}

case "${1:-status}" in
  up) up ;;
  restart)
    # The launchd worker is restarted by `up` itself; nohup processes need a stop first.
    if has server; then stop server; fi
    if has worker && ! use_launchd; then stop worker; fi
    up ;;
  down) down ;;
  status)
    for r in $ROLES; do
      if [ "$r" = worker ] && use_launchd; then agent_status; continue; fi
      if alive "$r"; then echo "$r: running (pid $(pidof_role "$r"))"; else echo "$r: stopped"; fi
    done
    ;;
  logs)
    files=(); for r in $ROLES; do files+=("$LOGS/$r.log"); done
    tail -f "${files[@]}" ;;
  *) echo "usage: $0 up|restart|down|status|logs [server|worker]"; exit 2 ;;
esac
