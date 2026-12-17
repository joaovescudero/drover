package main

import (
	"context"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/protocol"
)

func usageCLI(ctx context.Context, c *client.Client, tw *tabwriter.Writer, args []string) error {
	fs := flag.NewFlagSet("usage", flag.ExitOnError)
	from := fs.String("from", "", "first day YYYY-MM-DD (default: 29 days before --to)")
	to := fs.String("to", "", "last day YYYY-MM-DD (default: today)")
	p := fs.String("p", "", "project")
	w := fs.String("w", "", "worker id")
	prov := fs.String("provider", "", "provider or provider/model")
	by := fs.String("by", "project", "breakdown: project, worker, provider, step or task")
	fs.Parse(args)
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
