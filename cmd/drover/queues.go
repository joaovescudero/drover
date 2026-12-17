package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/queue"
)

type itemCounts struct{ total, finished, running, failed int }

func queueCounts(q protocol.Queue) itemCounts {
	var n itemCounts
	for _, it := range q.Items {
		if it.State == queue.ItemRemoved {
			continue
		}
		n.total++
		switch {
		case queue.ItemFinished(it.State):
			n.finished++
		case it.State == queue.ItemRunning:
			n.running++
		case it.State == queue.ItemFailed:
			n.failed++
		}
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
	case queue.ActionApprove, queue.ActionPause, queue.ActionResume, queue.ActionCancel, queue.ActionSkip:
		need := 2
		if args[0] == queue.ActionSkip {
			need = 3
		}
		if len(args) < need {
			return fmt.Errorf("usage: %s", u)
		}
		fs := flag.NewFlagSet("queue", flag.ExitOnError)
		m := fs.String("m", "", "reason (kept in the queue history)")
		fs.Parse(args[need:])
		path := client.Pathf("/api/queues/%s/%s", args[1], args[0])
		if args[0] == queue.ActionSkip {
			path = client.Pathf("/api/queues/%s/items/%s/skip", args[1], args[2])
		}
		if _, err := c.Do(ctx, "POST", path, protocol.QueueAction{Reason: *m}, &q); err != nil {
			return err
		}
	default:
		if _, err := c.Do(ctx, "GET", client.Pathf("/api/queues/%s", args[0]), nil, &q); err != nil {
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
		fmt.Fprintf(tw, "tracker read\t%s\n", localTime(*q.SyncedAt))
	} else {
		fmt.Fprintf(tw, "tracker read\tnot yet (next intake poll)\n")
	}
	fmt.Fprintln(tw, "\n#\tITEM\tSTATE\tBLOCKED BY\tRUN\tSTEP\tTITLE")
	for _, it := range q.Items {
		if it.State == queue.ItemRemoved {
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
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", localTime(e.TS), e.Item, change, e.Reason)
		}
	}
}
