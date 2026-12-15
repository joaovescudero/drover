// Command drover is a single binary with three roles:
//
//	drover server -c server.yaml    control plane + dashboard
//	drover worker -c worker.yaml    executes runs on this host
//	drover <cli command>            talk to the control plane
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	neturl "net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/engine"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/server"
	"github.com/joaovescudero/drover/internal/worker"
	"github.com/joaovescudero/drover/internal/workspace"
)

const usage = `drover — AI agent orchestrator

Roles:
  server  -c server.yaml               run the control plane + dashboard
  worker  -c worker.yaml               run a worker on this host
  validate <projects-dir>              validate every project config
  login   <project> [--data-dir D] [--setup-token]
                                       log the project's AI provider in on this host
                                       (separate Claude subscription per project)
  token                                generate a random token
  version                              print the binary version (also --version, -v)

CLI (env DROVER_URL, DROVER_TOKEN):
  projects                             list projects (ORIGEM: local, git or archive) and the
                                       status of server.yaml projects_source
  projects --refresh                   sync projects_source now and reload every project
  projects <id> [--set key=value...|--reset|--json|--apply file.json]
                                       show a project (project.yaml / override / effective),
                                       override project.yaml from the server (hosts=a,b|any,
                                       ai.model, ai.fallback_model, ai.timeout, ai.ping.*, intake.*,
                                       ingest.*, autopilot.*, external_writes.mode|<kind>;
                                       value "yaml" drops one override), reset all overrides,
                                       print settings as JSON or replace them from a file
                                       (skills and mcp_servers are edited this way)
  projects ping <id>                   ping the project's Claude subscription now (opens the
                                       5h window) on its worker's next heartbeat
  workers                              list workers (online, CPU, RAM, disk, battery, runs)
  workers <id> [--set key=value...|--reset|--json|--apply file.json]
                                       show a worker, override worker.yaml from the server
                                       (capacity, agent_slots, keep_awake, auto_update, projects=a,b|all|yaml;
                                       value "yaml" drops one override), reset all overrides,
                                       print settings as JSON or replace them from a file
                                       (skills and mcp_servers are edited this way)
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
                                       autopilot status, run now, pause/resume, edit
                                       limits (max_active_tasks, max_tasks_per_cycle,
                                       max_tasks_per_day, max_usage_pct,
                                       budget_usd_per_day, idle_interval) or reset to YAML
`

func main() {
	// git askpass mode: the worker points GIT_ASKPASS at this binary.
	if os.Getenv("DROVER_ASKPASS") == "1" && len(os.Args) == 2 {
		if strings.Contains(strings.ToLower(os.Args[1]), "username") {
			fmt.Println(os.Getenv(workspace.AskpassUserVar))
		} else {
			fmt.Println(os.Getenv(workspace.AskpassPassVar))
		}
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
	case "token":
		b := make([]byte, 24)
		rand.Read(b)
		fmt.Println(hex.EncodeToString(b))
	case "version", "--version", "-v":
		fmt.Println(versionString())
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

func signalCtx() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}

func runServer(args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	path := fs.String("c", "server.yaml", "config file")
	fs.Parse(args)
	cfg, err := server.LoadConfig(*path)
	if err != nil {
		return err
	}
	cfg.Version = binaryVersion()
	s, err := server.New(cfg, logger())
	if err != nil {
		return err
	}
	ctx, cancel := signalCtx()
	defer cancel()
	return s.Run(ctx)
}

func runWorker(args []string) error {
	fs := flag.NewFlagSet("worker", flag.ExitOnError)
	path := fs.String("c", "worker.yaml", "config file")
	fs.Parse(args)
	cfg, err := worker.LoadConfig(*path)
	if err != nil {
		return err
	}
	w, err := worker.New(cfg, logger())
	if err != nil {
		return err
	}
	ctx, cancel := signalCtx()
	defer cancel()
	return w.Run(ctx)
}

func validate(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: validate <projects-dir>")
	}
	entries, err := os.ReadDir(args[0])
	if err != nil {
		return err
	}
	bad := 0
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := config.LoadBundle(os.DirFS(filepath.Join(args[0], e.Name())))
		if err != nil {
			bad++
			fmt.Printf("✗ %s: %v\n", e.Name(), err)
			continue
		}
		if problems := engine.Lint(b); len(problems) > 0 {
			bad++
			fmt.Printf("✗ %s: template problems:\n  %s\n", e.Name(), strings.Join(problems, "\n  "))
			continue
		}
		names := make([]string, 0, len(b.Workflows))
		for n := range b.Workflows {
			names = append(names, n)
		}
		sort.Strings(names)
		auto := ""
		if b.Project.Autopilot.Enabled {
			auto = " autopilot=on"
		}
		fmt.Printf("✓ %s (%s) tracker=%s repos=%d workflows=%s version=%s%s\n", b.Project.ID, b.Project.Name,
			b.Project.Tracker.Type, len(b.Project.Repos), strings.Join(names, ","), b.Version, auto)
	}
	if bad > 0 {
		return fmt.Errorf("%d invalid project(s)", bad)
	}
	return nil
}

// login runs the provider's interactive login with the project's own
// CLAUDE_CONFIG_DIR, so each company subscription stays separate.
func login(args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	home, _ := os.UserHomeDir()
	dataDir := fs.String("data-dir", filepath.Join(home, ".drover"), "worker data dir")
	setupToken := fs.Bool("setup-token", false, "run `claude setup-token` (long-lived token for headless hosts) instead of interactive login")
	bin := fs.String("binary", "claude", "claude binary")
	if len(args) < 1 {
		return fmt.Errorf("usage: login <project>")
	}
	project := args[0]
	fs.Parse(args[1:])
	dir := workspace.NewLayout(*dataDir, project).ClaudeDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	cargs := []string{"/login"}
	if *setupToken {
		cargs = []string{"setup-token"}
		fmt.Printf("Store the printed token as CLAUDE_OAUTH_TOKEN=... in %s and set ai.oauth_token: secret:CLAUDE_OAUTH_TOKEN\n",
			filepath.Join(*dataDir, "secrets", project+".env"))
	}
	c := exec.Command(*bin, cargs...)
	env := []string{"CLAUDE_CONFIG_DIR=" + dir}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "ANTHROPIC_API_KEY=") && !strings.HasPrefix(kv, "CLAUDE_CODE_OAUTH_TOKEN=") && !strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") {
			env = append(env, kv)
		}
	}
	c.Env = env
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	fmt.Printf("Logging %s in with CLAUDE_CONFIG_DIR=%s\n", project, dir)
	return c.Run()
}

// ------------------------------------------------------------------ CLI

func cli(cmd string, args []string) error {
	url := os.Getenv("DROVER_URL")
	if url == "" {
		url = "http://127.0.0.1:7420"
	}
	tok := os.Getenv("DROVER_TOKEN")
	if tok == "" {
		return fmt.Errorf("unknown command %q or DROVER_TOKEN not set\n\n%s", cmd, usage)
	}
	c := client.New(url, tok)
	ctx := context.Background()
	tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	defer tw.Flush()
	need := func(n int, u string) error {
		if len(args) < n {
			return fmt.Errorf("usage: %s", u)
		}
		return nil
	}
	switch cmd {
	case "projects":
		if len(args) > 1 && args[0] == "ping" && !strings.HasPrefix(args[1], "-") {
			return pingCLI(ctx, c, args[1])
		}
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			return projectsCLI(ctx, c, tw, args[0], args[1:])
		}
		return projectsList(ctx, c, tw, args)
	case "workers":
		if len(args) > 0 && args[0] == "update" {
			if err := need(2, "workers update <id>"); err != nil {
				return err
			}
			if _, err := c.Do(ctx, "POST", "/api/workers/"+neturl.PathEscape(args[1])+"/update", nil, nil); err != nil {
				return err
			}
			fmt.Printf("update requested: %s installs the server's binary on its next heartbeat (executing runs resume after the restart)\n", args[1])
			return nil
		}
		if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
			return workersCLI(ctx, c, tw, args[0], args[1:])
		}
		var ws []protocol.Worker
		if _, err := c.Do(ctx, "GET", "/api/workers", nil, &ws); err != nil {
			return err
		}
		fmt.Fprintln(tw, "ID\tHOST\tONLINE\tRUNS\tSLOTS\tCPU\tRAM\tDISK\tBATTERY\tVERSION\tUPDATE\tPROJECTS\tLAST SEEN")
		for _, w := range ws {
			fmt.Fprintf(tw, "%s\t%s\t%v\t%d/%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", w.ID, w.Hostname, w.Online, len(w.ActiveRuns), w.Capacity,
				workerSlots(w), statCPU(w.Stats), statRatio(w.Stats, true), statRatio(w.Stats, false), statBattery(w.Stats),
				dash(w.Version), updateLine(w), strings.Join(w.Projects, ","), lastSeen(w.LastSeen))
		}
	case "runs":
		fs := flag.NewFlagSet("runs", flag.ExitOnError)
		p := fs.String("p", "", "project")
		s := fs.String("s", "", "status (comma separated)")
		fs.Parse(args)
		var runs []protocol.Run
		if _, err := c.Do(ctx, "GET", fmt.Sprintf("/api/runs?project=%s&status=%s", *p, *s), nil, &runs); err != nil {
			return err
		}
		fmt.Fprintln(tw, "ID\tPROJECT\tTASK\tSTATUS\tSTEP\tWAITING\tPR\tUPDATED")
		for _, r := range runs {
			status := r.Status
			if r.ClosedAt != nil {
				status += " (closed)"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Project, r.TaskKey, status, r.CurrentStep,
				r.WaitingFor, r.PRURL, r.UpdatedAt.Local().Format(time.DateTime))
		}
	case "usage":
		return usageCLI(ctx, c, tw, args)
	case "run":
		if err := need(2, "run <project> <task-key> [--repo R] [--now]"); err != nil {
			return err
		}
		fs := flag.NewFlagSet("run", flag.ExitOnError)
		repo := fs.String("repo", "", "repo name")
		now := fs.Bool("now", false, "queue immediately")
		fs.Parse(args[2:])
		var r protocol.Run
		if _, err := c.Do(ctx, "POST", "/api/runs", protocol.CreateRunRequest{Project: args[0], TaskKey: args[1], Repo: *repo, Start: *now}, &r); err != nil {
			return err
		}
		fmt.Fprintf(tw, "created %s (%s)\n", r.ID, r.Status)
	case "show":
		if err := need(1, "show <run>"); err != nil {
			return err
		}
		var out struct {
			Run         protocol.Run `json:"run"`
			ApprovalKey string       `json:"approval_key"`
		}
		if _, err := c.Do(ctx, "GET", "/api/runs/"+args[0], nil, &out); err != nil {
			return err
		}
		r := out.Run
		for _, kv := range [][2]string{{"id", r.ID}, {"project", r.Project}, {"task", r.TaskKey + " " + r.TaskTitle},
			{"repo", r.Repo}, {"status", r.Status}, {"step", r.CurrentStep}, {"waiting", r.WaitingFor}, {"message", r.Message},
			{"worker", r.WorkerID}, {"branch", r.Branch}, {"pr", r.PRURL}, {"cost", fmt.Sprintf("$%.2f", r.CostUSD)}, {"approval", out.ApprovalKey}, {"closed", closedInfo(r)}} {
			fmt.Fprintf(tw, "%s\t%s\n", kv[0], kv[1])
		}
	case "logs":
		if err := need(1, "logs <run> [-f]"); err != nil {
			return err
		}
		fs := flag.NewFlagSet("logs", flag.ExitOnError)
		follow := fs.Bool("f", false, "follow")
		fs.Parse(args[1:])
		var after int64
		for {
			var evs []protocol.Event
			if _, err := c.Do(ctx, "GET", fmt.Sprintf("/api/runs/%s/events?after=%d", args[0], after), nil, &evs); err != nil {
				return err
			}
			for _, e := range evs {
				fmt.Printf("%s %-14s %-6s %s\n", e.TS.Local().Format("15:04:05"), e.Step, e.Kind, e.Message)
				after = e.ID
			}
			if !*follow {
				return nil
			}
			time.Sleep(2 * time.Second)
		}
	case "start", "cancel":
		if err := need(1, cmd+" <run>"); err != nil {
			return err
		}
		_, err := c.Do(ctx, "POST", "/api/runs/"+args[0]+"/"+cmd, nil, nil)
		return err
	case "close":
		if err := need(1, "close <run> [-m reason] [--keep-pr]"); err != nil {
			return err
		}
		fs := flag.NewFlagSet("close", flag.ExitOnError)
		m := fs.String("m", "", "reason (goes to the task and PR comments)")
		keep := fs.Bool("keep-pr", false, "do not close the run's PR")
		fs.Parse(args[1:])
		req := protocol.CloseRequest{Comment: *m}
		if *keep {
			no := false
			req.ClosePR = &no
		}
		if _, err := c.Do(ctx, "POST", "/api/runs/"+args[0]+"/close", req, nil); err != nil {
			return err
		}
		fmt.Fprintf(tw, "closed %s\n", args[0])
	case "approve", "reject":
		if err := need(1, cmd+" <run> [-m comment] [--changes feedback]"); err != nil {
			return err
		}
		fs := flag.NewFlagSet(cmd, flag.ExitOnError)
		m := fs.String("m", "", "comment")
		changes := fs.String("changes", "", "ask for changes on the spec with this feedback (instead of approving/rejecting)")
		fs.Parse(args[1:])
		d := protocol.Decision{Approved: cmd == "approve", Comment: *m}
		if strings.TrimSpace(*changes) != "" {
			d = protocol.Decision{Changes: true, Comment: *changes}
		}
		_, err := c.Do(ctx, "POST", "/api/runs/"+args[0]+"/decision", d, nil)
		return err
	case "retry":
		if err := need(1, "retry <run> [--from step]"); err != nil {
			return err
		}
		fs := flag.NewFlagSet("retry", flag.ExitOnError)
		from := fs.String("from", "", "step id (default: failed step; @start for beginning)")
		fs.Parse(args[1:])
		_, err := c.Do(ctx, "POST", "/api/runs/"+args[0]+"/retry", protocol.RetryRequest{FromStep: *from}, nil)
		return err
	case "retry-failed":
		fs := flag.NewFlagSet("retry-failed", flag.ExitOnError)
		p := fs.String("p", "", "project")
		fs.StringVar(p, "project", "", "project")
		source := fs.String("source", "", "autopilot|manual (default: any)")
		dry := fs.Bool("dry-run", false, "only list the runs that would be retried")
		fs.Parse(args)
		if *source != "" && *source != "autopilot" && *source != "manual" {
			return fmt.Errorf("--source must be autopilot or manual")
		}
		if *dry {
			q := neturl.Values{"status": {protocol.StatusFailed}, "project": {*p}, "source": {*source}, "limit": {"1000000"}}
			var runs []protocol.Run
			if _, err := c.Do(ctx, "GET", "/api/runs?"+q.Encode(), nil, &runs); err != nil {
				return err
			}
			fmt.Fprintln(tw, "ID\tPROJECT\tTASK\tSTEP\tMESSAGE")
			n := 0
			for _, r := range runs {
				if r.ClosedAt != nil {
					continue
				}
				n++
				from := r.CurrentStep
				if from == "" || from == "end" {
					from = "@start"
				}
				msg, _, _ := strings.Cut(r.Message, "\n")
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.ID, r.Project, r.TaskKey, from, msg)
			}
			tw.Flush()
			fmt.Printf("%d run(s) would be retried\n", n)
			return nil
		}
		var out protocol.RetryFailedResponse
		if _, err := c.Do(ctx, "POST", "/api/runs/retry-failed", protocol.RetryFailedRequest{Project: *p, Source: *source}, &out); err != nil {
			return err
		}
		for _, id := range out.Retried {
			fmt.Fprintf(tw, "%s\tretried\t\n", id)
		}
		for _, sk := range out.Skipped {
			fmt.Fprintf(tw, "%s\tskipped\t%s\n", sk.ID, sk.Reason)
		}
		tw.Flush()
		fmt.Printf("%d retried, %d skipped\n", len(out.Retried), len(out.Skipped))
	case "answer":
		if err := need(1, "answer <run> [-a answer]... [-m notes] [--proceed] [--reject]"); err != nil {
			return err
		}
		fs := flag.NewFlagSet("answer", flag.ExitOnError)
		var answers multiFlag
		fs.Var(&answers, "a", "answer (repeat, in question order)")
		m := fs.String("m", "", "additional notes")
		proceed := fs.Bool("proceed", false, "continue without answers (agent states assumptions)")
		reject := fs.Bool("reject", false, "reject the task")
		fs.Parse(args[1:])
		if len(answers) == 0 && !*proceed && !*reject && *m == "" {
			var out struct {
				Run protocol.Run `json:"run"`
			}
			if _, err := c.Do(ctx, "GET", "/api/runs/"+args[0], nil, &out); err != nil {
				return err
			}
			var st struct {
				Ask *struct {
					Message   string   `json:"message"`
					Questions []string `json:"questions"`
				} `json:"ask"`
			}
			json.Unmarshal(out.Run.State, &st)
			if st.Ask == nil {
				return fmt.Errorf("run is not waiting for answers")
			}
			fmt.Println(st.Ask.Message)
			for i, q := range st.Ask.Questions {
				fmt.Printf("  %d. %s\n", i+1, q)
			}
			fmt.Println("\nanswer with: drover answer", args[0], "-a \"...\" -a \"...\"")
			return nil
		}
		_, err := c.Do(ctx, "POST", "/api/runs/"+args[0]+"/decision", protocol.Decision{Approved: !*reject, Answers: answers, Comment: *m}, nil)
		return err
	case "ingest":
		if err := need(1, "ingest <project> [-t title] [-l label]... [-f file]"); err != nil {
			return err
		}
		fs := flag.NewFlagSet("ingest", flag.ExitOnError)
		title := fs.String("t", "", "title (default: first line of the briefing)")
		file := fs.String("f", "", "briefing file (default: stdin)")
		var labels multiFlag
		fs.Var(&labels, "l", "extra label (repeatable)")
		fs.Parse(args[1:])
		var data []byte
		var err error
		if *file != "" {
			data, err = os.ReadFile(*file)
		} else {
			fmt.Fprintln(os.Stderr, "reading briefing from stdin (Ctrl-D to finish)…")
			data, err = io.ReadAll(os.Stdin)
		}
		if err != nil {
			return err
		}
		var in protocol.Ingest
		if _, err := c.Do(ctx, "POST", "/api/ingest", protocol.CreateIngestRequest{Project: args[0], Title: *title, Briefing: string(data), Labels: labels}, &in); err != nil {
			return err
		}
		fmt.Fprintf(tw, "ingest %s queued: %s\n", in.ID, in.Title)
	case "ingests":
		fs := flag.NewFlagSet("ingests", flag.ExitOnError)
		p := fs.String("p", "", "project")
		fs.Parse(args)
		var list []protocol.Ingest
		if _, err := c.Do(ctx, "GET", "/api/ingest?project="+*p, nil, &list); err != nil {
			return err
		}
		fmt.Fprintln(tw, "ID\tPROJECT\tSTATUS\tTASK\tRUN\tTITLE\tERROR")
		for _, in := range list {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", in.ID, in.Project, in.Status, in.TaskKey, in.RunID, in.Title, in.Error)
		}
	case "autopilot":
		if err := need(1, "autopilot <project> [--status|--now|--pause|--resume|--set key=value...|--reset]"); err != nil {
			return err
		}
		return autopilotCLI(ctx, c, tw, args[0], args[1:])
	case "queues":
		fs := flag.NewFlagSet("queues", flag.ExitOnError)
		p := fs.String("p", "", "project")
		all := fs.Bool("all", false, "include done and cancelled queues")
		fs.Parse(args)
		path := "/api/queues?project=" + neturl.QueryEscape(*p)
		if *all {
			path += "&all=1"
		}
		var qs []protocol.Queue
		if _, err := c.Do(ctx, "GET", path, nil, &qs); err != nil {
			return err
		}
		fmt.Fprintln(tw, "ID\tPROJECT\tPARENT\tSTATE\tITEMS\tDONE\tRUNNING\tFAILED\tTITLE")
		for _, q := range qs {
			n := queueCounts(q)
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\n", q.ID, q.Project, q.ParentKey, q.State, n["total"],
				n["done"]+n["skipped"], n["running"], n["failed"], q.ParentTitle)
		}
	case "queue":
		return queueCLI(ctx, c, tw, args)
	case "set-repo":
		if err := need(2, "set-repo <run> <repo>"); err != nil {
			return err
		}
		_, err := c.Do(ctx, "POST", "/api/runs/"+args[0]+"/repo", protocol.SetRepoRequest{Repo: args[1]}, nil)
		return err
	default:
		return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
	}
	return nil
}

func queueCounts(q protocol.Queue) map[string]int {
	n := map[string]int{}
	for _, it := range q.Items {
		if it.State == "removed" {
			continue
		}
		n["total"]++
		n[it.State]++
	}
	return n
}

func queueCLI(ctx context.Context, c *client.Client, tw *tabwriter.Writer, args []string) error {
	const u = "queue <id> | queue adopt <project> <parent-key> | queue approve|pause|resume|cancel <id> [-m reason] | queue skip <id> <item> [-m reason]"
	if len(args) == 0 {
		return fmt.Errorf("usage: %s", u)
	}
	var q protocol.Queue
	switch args[0] {
	case "adopt":
		if len(args) < 3 {
			return fmt.Errorf("usage: queue adopt <project> <parent-key>")
		}
		if _, err := c.Do(ctx, "POST", "/api/queues", protocol.QueueCreate{Project: args[1], ParentKey: args[2]}, &q); err != nil {
			return err
		}
		fmt.Fprintf(tw, "queue %s (%s) for %s %s: sub-tasks are read on the next intake poll; then `drover queue approve %s`\n",
			q.ID, q.State, q.Project, q.ParentKey, q.ID)
		return nil
	case "approve", "pause", "resume", "cancel", "skip":
		need := 2
		if args[0] == "skip" {
			need = 3
		}
		if len(args) < need {
			return fmt.Errorf("usage: %s", u)
		}
		fs := flag.NewFlagSet("queue", flag.ExitOnError)
		m := fs.String("m", "", "reason (kept in the queue history)")
		fs.Parse(args[need:])
		path := "/api/queues/" + neturl.PathEscape(args[1]) + "/" + args[0]
		if args[0] == "skip" {
			path = "/api/queues/" + neturl.PathEscape(args[1]) + "/items/" + neturl.PathEscape(args[2]) + "/skip"
		}
		if _, err := c.Do(ctx, "POST", path, protocol.QueueAction{Reason: *m}, &q); err != nil {
			return err
		}
	default:
		if _, err := c.Do(ctx, "GET", "/api/queues/"+neturl.PathEscape(args[0]), nil, &q); err != nil {
			return err
		}
	}
	printQueue(tw, q)
	return nil
}

func printQueue(tw *tabwriter.Writer, q protocol.Queue) {
	fmt.Fprintf(tw, "queue\t%s\nproject\t%s\nparent\t%s %s\nstate\t%s\n", q.ID, q.Project, q.ParentKey, q.ParentTitle, q.State)
	if q.Problem != "" {
		fmt.Fprintf(tw, "problem\t%s\n", q.Problem)
	}
	if q.SyncedAt != nil {
		fmt.Fprintf(tw, "tracker read\t%s\n", q.SyncedAt.Local().Format(time.DateTime))
	} else {
		fmt.Fprintf(tw, "tracker read\tnot yet (next intake poll)\n")
	}
	fmt.Fprintln(tw, "\n#\tITEM\tSTATE\tBLOCKED BY\tRUN\tSTEP\tTITLE")
	for _, it := range q.Items {
		if it.State == "removed" {
			continue
		}
		run := it.RunID
		if run != "" && it.RunStatus != "" {
			run += " (" + it.RunStatus + ")"
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", it.Position, it.Key, it.State, strings.Join(it.BlockedBy, ","), run, it.RunStep, it.Title)
	}
	if len(q.Events) > 0 {
		fmt.Fprintln(tw, "\nWHEN\tITEM\tCHANGE\tREASON")
		for i := len(q.Events) - 1; i >= 0; i-- {
			e := q.Events[i]
			change := e.From + " → " + e.To
			if e.From == "" {
				change = e.To
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", e.TS.Local().Format(time.DateTime), e.Item, change, e.Reason)
		}
	}
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func workerSlots(w protocol.Worker) string {
	if w.Config == nil {
		return "-"
	}
	busy := 0
	if w.Stats != nil {
		busy = w.Stats.AgentsBusy
	}
	return fmt.Sprintf("%d/%d", busy, w.Config.AgentSlots)
}

func statCPU(st *protocol.HostStats) string {
	if st == nil || st.CPUPct == nil {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", *st.CPUPct)
}

func statRatio(st *protocol.HostStats, mem bool) string {
	if st == nil {
		return "-"
	}
	u, t := st.DiskUsed, st.DiskTotal
	if mem {
		u, t = st.MemUsed, st.MemTotal
	}
	if t == 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f%% of %s", 100*float64(u)/float64(t), gib(t))
}

func gib(b uint64) string { return fmt.Sprintf("%.0fG", float64(b)/(1<<30)) }

func statBattery(st *protocol.HostStats) string {
	if st == nil || st.Battery == nil {
		return "-"
	}
	s := fmt.Sprintf("%.0f%%", st.Battery.Pct)
	if st.Battery.Charging {
		s += " charging"
	} else if !st.Battery.OnAC {
		s += " on battery"
	}
	return s
}

func lastSeen(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.Local().Format(time.DateTime)
}

// workersCLI shows one worker and edits its server-side settings.
func workersCLI(ctx context.Context, c *client.Client, tw *tabwriter.Writer, id string, args []string) error {
	fs := flag.NewFlagSet("workers", flag.ExitOnError)
	reset := fs.Bool("reset", false, "drop every override (back to worker.yaml)")
	asJSON := fs.Bool("json", false, "print the settings as JSON")
	apply := fs.String("apply", "", "replace the settings with this JSON file (- = stdin)")
	var sets multiFlag
	fs.Var(&sets, "set", "override key=value (repeatable)")
	fs.Parse(args)
	find := func() (*protocol.Worker, error) {
		var ws []protocol.Worker
		if _, err := c.Do(ctx, "GET", "/api/workers", nil, &ws); err != nil {
			return nil, err
		}
		for i := range ws {
			if ws[i].ID == id {
				return &ws[i], nil
			}
		}
		return nil, fmt.Errorf("unknown worker %s", id)
	}
	w, err := find()
	if err != nil {
		return err
	}
	path := "/api/workers/" + id + "/settings"
	switch {
	case *reset:
		if _, err := c.Do(ctx, "DELETE", path, nil, nil); err != nil {
			return err
		}
	case *apply != "":
		var b []byte
		if *apply == "-" {
			b, err = io.ReadAll(os.Stdin)
		} else {
			b, err = os.ReadFile(*apply)
		}
		if err != nil {
			return err
		}
		var ws protocol.WorkerSettings
		if err := json.Unmarshal(b, &ws); err != nil {
			return fmt.Errorf("%s: %w", *apply, err)
		}
		if _, err := c.Do(ctx, "PUT", path, ws, nil); err != nil {
			return err
		}
	case len(sets) > 0:
		ws := w.Settings
		for _, kv := range sets {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("--set expects key=value, got %q", kv)
			}
			if err := setWorkerKey(&ws, strings.TrimSpace(k), strings.TrimSpace(v)); err != nil {
				return err
			}
		}
		if _, err := c.Do(ctx, "PUT", path, ws, nil); err != nil {
			return err
		}
	}
	if w, err = find(); err != nil {
		return err
	}
	if *asJSON {
		b, _ := json.MarshalIndent(w.Settings, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	fmt.Fprintf(tw, "worker\t%s (%s)\n", w.ID, w.Hostname)
	fmt.Fprintf(tw, "online\t%v, last seen %s\n", w.Online, lastSeen(w.LastSeen))
	fmt.Fprintf(tw, "cpu\t%s\nram\t%s\ndisk\t%s\nbattery\t%s\n", statCPU(w.Stats), statRatio(w.Stats, true), statRatio(w.Stats, false), statBattery(w.Stats))
	if cf := w.Config; cf != nil {
		fmt.Fprintf(tw, "runs\t%d/%d\nagent slots\t%s\nkeep awake\t%v\nauto update\t%v\n", len(w.ActiveRuns), cf.Capacity, workerSlots(*w), cf.KeepAwake, w.AutoUpdate)
		p := strings.Join(cf.Projects, ",")
		if p == "" {
			p = "all assigned"
		}
		skills := cf.Skills
		if len(w.Settings.Skills) > 0 {
			skills = nil
			for _, s := range w.Settings.Skills {
				skills = append(skills, skillLabel(s))
			}
		}
		fmt.Fprintf(tw, "projects\t%s\nskills\t%s\nmcp servers\t%s\n", p, strings.Join(skills, ", "), strings.Join(cf.MCPServers, ", "))
	}
	state := "none (worker.yaml)"
	if w.Settings.Version != "" {
		state = "saved " + w.Settings.UpdatedAt.Local().Format(time.DateTime)
		if !w.Applied {
			state += ", not applied yet (worker offline or older)"
		}
	}
	fmt.Fprintf(tw, "overrides\t%s\n", state)
	fmt.Fprintf(tw, "version\t%s (server %s)\nupdate\t%s\n", dash(w.Version), dash(w.ServerVersion), updateLine(*w))
	return nil
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// updateLine is a worker's self-update verdict for the CLI.
func updateLine(w protocol.Worker) string {
	switch w.UpdateState {
	case "":
		return "-"
	case protocol.WorkerPending:
		if u := w.Update; u != nil && u.Waiting > 0 {
			return fmt.Sprintf("pending (waiting for %d step(s))", u.Waiting)
		}
		return "pending"
	case protocol.WorkerFailed:
		return "failed: " + w.UpdateError
	case protocol.WorkerNoBinary:
		return "no binary for " + w.OS + "/" + w.Arch
	}
	return strings.ReplaceAll(w.UpdateState, "_", " ")
}

func setWorkerKey(ws *protocol.WorkerSettings, k, v string) error {
	if v == "yaml" {
		switch k {
		case "capacity":
			ws.Capacity = nil
		case "agent_slots":
			ws.AgentSlots = nil
		case "keep_awake":
			ws.KeepAwake = nil
		case "auto_update":
			ws.AutoUpdate = nil
		case "projects":
			ws.Projects = nil
		default:
			return fmt.Errorf("unknown key %q (capacity, agent_slots, keep_awake, auto_update, projects)", k)
		}
		return nil
	}
	switch k {
	case "capacity", "agent_slots":
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		if k == "capacity" {
			ws.Capacity = &n
		} else {
			ws.AgentSlots = &n
		}
	case "keep_awake", "auto_update":
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		if k == "keep_awake" {
			ws.KeepAwake = &b
		} else {
			ws.AutoUpdate = &b
		}
	case "projects":
		ps := []string{}
		if v != "all" && v != "" {
			for _, p := range strings.Split(v, ",") {
				if p = strings.TrimSpace(p); p != "" {
					ps = append(ps, p)
				}
			}
		}
		ws.Projects = &ps
	default:
		return fmt.Errorf("unknown key %q (capacity, agent_slots, keep_awake, auto_update, projects)", k)
	}
	return nil
}

func autopilotCLI(ctx context.Context, c *client.Client, tw *tabwriter.Writer, project string, args []string) error {
	fs := flag.NewFlagSet("autopilot", flag.ExitOnError)
	now := fs.Bool("now", false, "start a cycle as soon as the guards allow")
	pause := fs.Bool("pause", false, "pause the loop")
	resume := fs.Bool("resume", false, "resume the loop")
	reset := fs.Bool("reset", false, "drop limit overrides (back to project.yaml)")
	fs.Bool("status", false, "show status (default)")
	var sets multiFlag
	fs.Var(&sets, "set", "limit override key=value (repeatable)")
	fs.Parse(args)
	base := "/api/autopilot/" + project
	switch {
	case *pause, *resume, *now:
		action := map[bool]string{true: "pause"}[*pause]
		if *resume {
			action = "resume"
		} else if *now {
			action = "run"
		}
		if _, err := c.Do(ctx, "POST", base+"/"+action, nil, nil); err != nil {
			return err
		}
	case *reset:
		if _, err := c.Do(ctx, "DELETE", base+"/limits", nil, nil); err != nil {
			return err
		}
	case len(sets) > 0:
		var o config.LimitOverrides
		for _, kv := range sets {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("--set expects key=value, got %q", kv)
			}
			if err := o.Set(strings.TrimSpace(k), v); err != nil {
				return err
			}
		}
		if _, err := c.Do(ctx, "PUT", base+"/limits", o, nil); err != nil {
			return err
		}
	}
	var list []protocol.AutopilotStatus
	if _, err := c.Do(ctx, "GET", "/api/autopilot?project="+project, nil, &list); err != nil {
		return err
	}
	if len(list) == 0 {
		return fmt.Errorf("unknown project %q", project)
	}
	st := list[0]
	state := "due"
	if !st.Enabled {
		state = "disabled"
	} else if !st.Due {
		state = st.Reason
	}
	next := ""
	if st.NextAt != nil {
		next = " (next " + st.NextAt.Local().Format(time.DateTime) + ")"
	}
	usage := fmt.Sprintf("%.0f%% (%s)", st.UsagePct, st.QuotaSource)
	if st.Usage != nil && !st.Usage.ResetsAt.IsZero() {
		usage += " resets " + st.Usage.ResetsAt.Local().Format(time.DateTime)
	}
	for _, kv := range [][2]string{{"project", st.Project}, {"state", state + next}, {"detail", st.Detail},
		{"paused", fmt.Sprint(st.Paused) + " " + st.PausedReason}, {"usage", usage}, {"cost 24h", fmt.Sprintf("$%.2f", st.CostToday)},
		{"active tasks", fmt.Sprint(st.Active)}, {"created 24h", fmt.Sprint(st.Today)}} {
		fmt.Fprintf(tw, "%s\t%s\n", kv[0], kv[1])
	}
	lim, _ := json.Marshal(st.Limits)
	var limits map[string]any
	json.Unmarshal(lim, &limits)
	fmt.Fprintln(tw, "\nLIMIT\tVALUE\tSOURCE")
	for _, k := range config.LimitKeys {
		fmt.Fprintf(tw, "%s\t%v\t%s\n", k, limits[k], st.Sources[k])
	}
	fmt.Fprintln(tw, "\nCYCLE\tSTATUS\tSTARTED\tTASKS\tSUMMARY")
	for _, cy := range st.Cycles {
		sum := cy.Summary
		if cy.Reason != "" {
			sum = cy.Reason + ": " + sum
		}
		if cy.Error != "" {
			sum = cy.Error
		}
		if i := strings.IndexByte(sum, '\n'); i >= 0 {
			sum = sum[:i]
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", cy.ID, cy.Status, cy.StartedAt.Local().Format(time.DateTime), len(cy.Tasks), sum)
	}
	return nil
}

// closedInfo describes a closed failed run for `show` ("" when not closed).
func closedInfo(r protocol.Run) string {
	if r.ClosedAt == nil {
		return ""
	}
	out := r.ClosedAt.Local().Format(time.DateTime) + " (tracker: " + r.CloseStatus
	if r.CloseError != "" {
		out += ": " + r.CloseError
	}
	out += ")"
	if r.CloseComment != "" {
		out += " — " + r.CloseComment
	}
	return out
}

func usageCLI(ctx context.Context, c *client.Client, tw *tabwriter.Writer, args []string) error {
	fs := flag.NewFlagSet("usage", flag.ExitOnError)
	from := fs.String("from", "", "first day YYYY-MM-DD (default: 29 days before --to)")
	to := fs.String("to", "", "last day YYYY-MM-DD (default: today)")
	p := fs.String("p", "", "project")
	w := fs.String("w", "", "worker id")
	prov := fs.String("provider", "", "provider or provider/model")
	by := fs.String("by", "project", "breakdown: project, worker, provider, step or task")
	fs.Parse(args)
	// Days are this machine's days: send its zone, and today's date from its clock.
	if *to == "" {
		*to = time.Now().Format(time.DateOnly)
	}
	q := url.Values{}
	for k, v := range map[string]string{"from": *from, "to": *to, "project": *p, "worker": *w, "provider": *prov,
		"tz": localZone()} {
		if v != "" {
			q.Set(k, v)
		}
	}
	var rep protocol.UsageReport
	if _, err := c.Do(ctx, "GET", "/api/usage?"+q.Encode(), nil, &rep); err != nil {
		return err
	}
	last := rep.To.AddDate(0, 0, -1)
	t := rep.Total
	fmt.Fprintf(tw, "%s → %s\t$%.2f (API price)\t%s tokens\t%d runs\t%d autopilot cycles\n",
		rep.From.Format(time.DateOnly), last.Format(time.DateOnly), t.CostUSD, fmtTokens(usageTokens(t)), t.Runs, t.Cycles)
	for _, s := range rep.Subscriptions {
		x := "-"
		if s.FeeUSD > 0 {
			x = fmt.Sprintf("%.1fx", s.CostUSD/s.FeeUSD)
		}
		fmt.Fprintf(tw, "subscription %s\t$%.2f of fee in range\t%s API-price value\t%s\n", s.ID, s.FeeUSD, fmt.Sprintf("$%.2f", s.CostUSD), x)
	}
	if t.Legacy > 0 {
		fmt.Fprintf(tw, "note\t%d runs/cycles predate token capture: cost only\n", t.Legacy)
	}
	fmt.Fprintln(tw)
	if *by == "task" {
		fmt.Fprintln(tw, "TASK\tPROJECT\tSTATUS\tCOST\tINPUT\tOUTPUT\tCACHE READ\tCACHE WRITE\tTITLE")
		for _, k := range rep.Tasks {
			key := k.TaskKey
			if k.CycleID != "" {
				key = "autopilot " + k.CycleID
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t$%.2f\t%s\t%s\t%s\t%s\t%s\n", key, k.Project, k.Status, k.CostUSD,
				fmtTokens(k.InputTokens), fmtTokens(k.OutputTokens), fmtTokens(k.CacheReadTokens), fmtTokens(k.CacheWriteTokens), k.TaskTitle)
		}
		return nil
	}
	groups := map[string][]protocol.UsageGroup{"project": rep.Projects, "worker": rep.Workers,
		"provider": rep.Providers, "step": rep.Steps}[*by]
	if groups == nil {
		return fmt.Errorf("--by must be project, worker, provider, step or task")
	}
	fmt.Fprintf(tw, "%s\tCOST\tINPUT\tOUTPUT\tCACHE READ\tCACHE WRITE\tRUNS\n", strings.ToUpper(*by))
	for _, g := range groups {
		name := g.Key
		if g.Label != "" && g.Label != g.Key {
			name += " (" + g.Label + ")"
		}
		fmt.Fprintf(tw, "%s\t$%.2f\t%s\t%s\t%s\t%s\t%d\n", name, g.CostUSD, fmtTokens(g.InputTokens),
			fmtTokens(g.OutputTokens), fmtTokens(g.CacheReadTokens), fmtTokens(g.CacheWriteTokens), g.Runs)
	}
	return nil
}

func usageTokens(s protocol.UsageSum) int64 {
	return s.InputTokens + s.OutputTokens + s.CacheReadTokens + s.CacheWriteTokens
}

func fmtTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

// localZone returns this machine's IANA zone name ("" when unknown: the
// server then uses UTC): $TZ, else the zoneinfo path /etc/localtime links to.
func localZone() string {
	if tz := strings.TrimPrefix(os.Getenv("TZ"), ":"); tz != "" && !strings.HasPrefix(tz, "/") {
		return tz
	}
	if l := time.Local.String(); l != "Local" && l != "" {
		return l
	}
	if dst, err := os.Readlink("/etc/localtime"); err == nil {
		if i := strings.Index(dst, "zoneinfo/"); i >= 0 {
			return dst[i+len("zoneinfo/"):]
		}
	}
	return ""
}
