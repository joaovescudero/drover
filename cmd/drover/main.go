package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/joaovescudero/drover/internal/buildinfo"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/workspace"
)

var usage = `drover — AI agent orchestrator

Roles:
  server  -c server.yaml               run the control plane + dashboard
  worker  -c worker.yaml               run a worker on this host
  validate <projects-dir>              validate every project config
  login   <project> [-c worker.yaml] [--data-dir D] [--setup-token]
                                       log the project's AI provider in on this host
                                       (separate Claude subscription per project; with -c,
                                       where the worker looks: data_dir, ai.config_dir)
  login   <project> --remote --worker <id> [--mode setup_token|login]
                                       log the project in on a worker through the control
                                       plane (env DROVER_URL, DROVER_TOKEN): prints the
                                       authorization URL, asks for the code; setup_token
                                       (default) stores CLAUDE_OAUTH_TOKEN in the project's
                                       .env on the worker, login fills its CLAUDE_CONFIG_DIR
  pair    <server-url> <code> [-c ~/.drover/worker.yaml] [--force]
                                       connect this host as a new worker with a pairing code
                                       (from drover workers pair): writes worker.yaml and
                                       worker.token (0600) next to it; never overwrites them
                                       without --force
  secrets request <dst-project> --from <src-worker>/<src-project> [--only K1,K2] [--force|--merge]
          [-c ~/.drover/worker.yaml]   copy a project's .env from another worker (or another
                                       project on this host), end-to-end encrypted: prints a
                                       fingerprint XXXX-XXXX-XXXX and waits for the source;
                                       an existing .env needs --force (replace) or --merge
                                       (update only the received keys)
  secrets pending [-c worker.yaml]     list transfer requests waiting for this worker to send
  secrets send <transfer-id> [--yes] [-c worker.yaml]
                                       show the fingerprint, ask to confirm it matches the
                                       destination's, encrypt and send the .env (or the
                                       --only keys); answering no rejects the request
  token                                generate a random token
  version                              print the binary version (also --version, -v)

CLI (env DROVER_URL, DROVER_TOKEN):
  projects                             list projects (ORIGIN: local, git or archive) and the
                                       status of server.yaml projects_source
  projects --refresh                   sync projects_source now and reload every project
  projects <id> [--set key=value...|--reset|--json|--apply file.json]
                                       show a project (project.yaml / override / effective),
                                       override project.yaml from the server (the keys of the
                                       KEY column; hosts=a,b|any; value "yaml" drops one
                                       override, external_writes=yaml the block), reset all overrides,
                                       print settings as JSON or replace them from a file
                                       (skills and mcp_servers are edited this way)
  projects ping <id>                   ping the project's Claude subscription now (opens the
                                       5h window) on its worker's next heartbeat
  workers                              list workers (online, CPU, RAM, disk, battery, runs)
  workers <id> [--set key=value...|--reset|--json|--apply file.json]
` + wrapHelp("show a worker, override worker.yaml from the server ("+
	strings.Join(config.Keys(protocol.WorkerSettings{}), ", ")+"; projects=a,b|all|yaml; value \"yaml\" drops one override), "+
	"reset all overrides, print settings as JSON or replace them from a file (skills and mcp_servers are edited this way)") + `  workers pair <id> [--projects a,b] [--ttl 10m]
                                       create a single-use pairing code (XXXX-XXXX, default
                                       10m, max 1h) for a new worker; prints the drover pair
                                       command to run on the new host
  workers pairings [cancel <pairing-id>]
                                       list pending pairing codes, or cancel one
  workers revoke <id>                  revoke a paired worker's token (next request: 401)
  logins [-w worker] [-p project]      list remote Claude logins (drover login --remote)
  workers update <id>                  update the worker's binary now (from this server),
                                       interrupting executing runs (they resume after the
                                       restart); works with auto_update off too
  runs [-p project] [-s status]        list runs
  run <project> <task-key> [--repo R] [--now]
                                       create a run (pending unless --now)
  show <run>                           run details
  logs <run> [-f]                      run events
  start|cancel <run>
  close <run> [-m reason] [--keep-pr]  close a failed run: it stops asking for attention;
                                       a worker comments on the task, applies the
                                       "closed" transition and closes the PR
                                       (external_writes permitting). Run it again
                                       when the tracker/PR update failed to retry it
  approve <run> [-m comment]           approve (the comment goes to the implementation)
  approve <run> --changes "feedback"   ask for changes: back to refinement, the spec is redone
  reject <run> -m reason
  retry <run> [--from step]
  retry-failed [-p project] [--source autopilot|manual] [--dry-run]
                                       retry every failed run not closed, each from
                                       the step it failed at; prints retried and
                                       skipped runs (--dry-run only lists them)
  set-repo <run> <repo>
  answer <run> [-a answer]... [-m notes] [--proceed] [--reject]
                                       answer a refinement question set (in order)
  ingest <project> [-t title] [-l label]... [-f file]
                                       drop a briefing into the inbox (stdin if no -f)
  ingests [-p project]                 list inbox items
  usage [--from D] [--to D] [-p project] [-w worker] [--provider P] [--by project|worker|provider|step|task]
                                       agent usage in a date range (default: last 30 days):
                                       API-price estimate in $ and tokens
  queues [-p project] [--all]          list task queues (open ones unless --all)
  queue <id>                           a queue: state, items in order, blockers, history
  queue adopt <project> <parent-key>   turn a parent task into a queue: its sub-tasks and
                                       their "blocked by" are read from the tracker on the
                                       next intake poll; approve it to start
  queue approve|pause|resume|cancel <id> [-m reason]
  queue skip <id> <item-key> [-m reason]
                                       skip an item (failed, held or waiting): its
                                       dependents are freed
  autopilot <project> [--status|--now|--pause|--resume|--set key=value...|--reset]
` + wrapHelp("autopilot status, run now, pause/resume, edit limits ("+
	strings.Join(config.Keys(config.LimitOverrides{}), ", ")+") or reset to YAML")

func wrapHelp(s string) string {
	const indent, width = 39, 90
	var b strings.Builder
	n := width
	for _, w := range strings.Fields(s) {
		if n+1+len(w) > width {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(strings.Repeat(" ", indent))
			n = indent
		} else {
			b.WriteByte(' ')
			n++
		}
		b.WriteString(w)
		n += len(w)
	}
	return b.String() + "\n"
}

func main() {
	if cred, ok := workspace.AnswerAskpass(os.Args[1:], os.Getenv); ok {
		fmt.Println(cred)
		return
	}
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "server":
		err = runServer(args)
	case "worker":
		err = runWorker(args)
	case "validate":
		err = validate(args)
	case "login":
		err = login(args)
	case "pair":
		err = pairMain(args)
	case "secrets":
		err = secretsMain(args)
	case "token":
		b := make([]byte, 24)
		rand.Read(b)
		fmt.Println(hex.EncodeToString(b))
	case "version", "--version", "-v":
		fmt.Println(buildinfo.String())
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		err = cli(cmd, args)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
