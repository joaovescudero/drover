package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/server"
)

func cli(cmd string, args []string) error {
	base := cmp.Or(os.Getenv("DROVER_URL"), "http://"+server.DefaultListen)
	tok := os.Getenv("DROVER_TOKEN")
	if tok == "" {
		return fmt.Errorf("unknown command %q or DROVER_TOKEN not set\n\n%s", cmd, usage)
	}
	c := client.New(base, tok)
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
		if len(args) > 0 {
			switch args[0] {
			case "pair":
				return workersPairCLI(ctx, c, args[1:])
			case "pairings":
				return workersPairingsCLI(ctx, c, tw, args[1:])
			case "revoke":
				return workersRevokeCLI(ctx, c, args[1:])
			}
		}
		if len(args) > 0 && args[0] == "update" {
			if err := need(2, "workers update <id>"); err != nil {
				return err
			}
			if _, err := c.Do(ctx, "POST", client.Pathf("/api/workers/%s/update", args[1]), nil, nil); err != nil {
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
		if _, err := c.Do(ctx, "GET", "/api/runs?"+url.Values{"project": {*p}, "status": {*s}}.Encode(), nil, &runs); err != nil {
			return err
		}
		fmt.Fprintln(tw, "ID\tPROJECT\tTASK\tSTATUS\tSTEP\tWAITING\tPR\tUPDATED")
		for _, r := range runs {
			status := r.Status
			if r.ClosedAt != nil {
				status += " (closed)"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Project, r.TaskKey, status, r.CurrentStep,
				r.WaitingFor, r.PRURL, localTime(r.UpdatedAt))
		}
	case "usage":
		return usageCLI(ctx, c, tw, args)
	case "logins":
		return loginsCLI(ctx, c, tw, args)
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
		var out protocol.RunDetail
		if _, err := c.Do(ctx, "GET", client.Pathf("/api/runs/%s", args[0]), nil, &out); err != nil {
			return err
		}
		r := *out.Run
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
			if _, err := c.Do(ctx, "GET", client.Pathf("/api/runs/%s/events", args[0])+"?after="+strconv.FormatInt(after, 10), nil, &evs); err != nil {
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
		_, err := c.Do(ctx, "POST", client.Pathf("/api/runs/%s/%s", args[0], cmd), nil, nil)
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
		if _, err := c.Do(ctx, "POST", client.Pathf("/api/runs/%s/close", args[0]), req, nil); err != nil {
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
		_, err := c.Do(ctx, "POST", client.Pathf("/api/runs/%s/decision", args[0]), d, nil)
		return err
	case "retry":
		if err := need(1, "retry <run> [--from step]"); err != nil {
			return err
		}
		fs := flag.NewFlagSet("retry", flag.ExitOnError)
		from := fs.String("from", "", "step id (default: failed step; @start for beginning)")
		fs.Parse(args[1:])
		_, err := c.Do(ctx, "POST", client.Pathf("/api/runs/%s/retry", args[0]), protocol.RetryRequest{FromStep: *from}, nil)
		return err
	case "retry-failed":
		fs := flag.NewFlagSet("retry-failed", flag.ExitOnError)
		p := fs.String("p", "", "project")
		fs.StringVar(p, "project", "", "project")
		source := fs.String("source", "", "autopilot|manual (default: any)")
		dry := fs.Bool("dry-run", false, "only list the runs that would be retried")
		fs.Parse(args)
		if *source != "" && *source != protocol.SourceAutopilot && *source != protocol.SourceManual {
			return fmt.Errorf("--source must be %s or %s", protocol.SourceAutopilot, protocol.SourceManual)
		}
		var out protocol.RetryFailedResponse
		req := protocol.RetryFailedRequest{Project: *p, Source: *source, DryRun: *dry}
		if _, err := c.Do(ctx, "POST", "/api/runs/retry-failed", req, &out); err != nil {
			return err
		}
		if *dry {
			fmt.Fprintln(tw, "ID\tPROJECT\tTASK\tSTEP\tMESSAGE")
			for _, r := range out.Runs {
				msg, _, _ := strings.Cut(r.Message, "\n")
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.ID, r.Project, r.TaskKey, protocol.RetryFrom(r.CurrentStep), msg)
			}
			tw.Flush()
			fmt.Printf("%d run(s) would be retried\n", len(out.Runs))
			return nil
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
			var out protocol.RunDetail
			if _, err := c.Do(ctx, "GET", client.Pathf("/api/runs/%s", args[0]), nil, &out); err != nil {
				return err
			}
			st, err := protocol.DecodeRunState(out.Run.State)
			if err != nil {
				return err
			}
			if st.Ask == nil {
				return fmt.Errorf("run is not waiting for answers")
			}
			fmt.Println(st.Ask.Message)
			for i, q := range st.Ask.Questions() {
				fmt.Printf("  %d. %s\n", i+1, q)
			}
			fmt.Println("\nanswer with: drover answer", args[0], "-a \"...\" -a \"...\"")
			return nil
		}
		_, err := c.Do(ctx, "POST", client.Pathf("/api/runs/%s/decision", args[0]), protocol.Decision{Approved: !*reject, Answers: answers, Comment: *m}, nil)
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
		if _, err := c.Do(ctx, "GET", "/api/ingest?"+url.Values{"project": {*p}}.Encode(), nil, &list); err != nil {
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
		query := url.Values{"project": {*p}}
		if *all {
			query.Set("all", "1")
		}
		path := "/api/queues?" + query.Encode()
		var qs []protocol.Queue
		if _, err := c.Do(ctx, "GET", path, nil, &qs); err != nil {
			return err
		}
		fmt.Fprintln(tw, "ID\tPROJECT\tPARENT\tSTATE\tITEMS\tDONE\tRUNNING\tFAILED\tTITLE")
		for _, q := range qs {
			n := queueCounts(q)
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\n", q.ID, q.Project, q.ParentKey, q.State, n.total,
				n.finished, n.running, n.failed, q.ParentTitle)
		}
	case "queue":
		return queueCLI(ctx, c, tw, args)
	case "set-repo":
		if err := need(2, "set-repo <run> <repo>"); err != nil {
			return err
		}
		_, err := c.Do(ctx, "POST", client.Pathf("/api/runs/%s/repo", args[0]), protocol.SetRepoRequest{Repo: args[1]}, nil)
		return err
	default:
		return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
	}
	return nil
}

func closedInfo(r protocol.Run) string {
	if r.ClosedAt == nil {
		return ""
	}
	out := localTime(*r.ClosedAt) + " (tracker: " + r.CloseStatus
	if r.CloseError != "" {
		out += ": " + r.CloseError
	}
	out += ")"
	if r.CloseComment != "" {
		out += " — " + r.CloseComment
	}
	return out
}

func localTime(t time.Time) string { return t.Local().Format(time.DateTime) }

func localMinute(t time.Time) string { return t.Local().Format("2006-01-02 15:04") }
