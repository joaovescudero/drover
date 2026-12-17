package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"strings"
	"text/tabwriter"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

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
	base := client.Pathf("/api/autopilot/%s", project)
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
			if err := config.SetKey(&o, strings.TrimSpace(k), v); err != nil {
				return err
			}
		}
		if _, err := c.Do(ctx, "PUT", base+"/limits", o, nil); err != nil {
			return err
		}
	}
	var list []protocol.AutopilotStatus
	if _, err := c.Do(ctx, "GET", "/api/autopilot?"+url.Values{"project": {project}}.Encode(), nil, &list); err != nil {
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
		next = " (next " + localTime(*st.NextAt) + ")"
	}
	usage := fmt.Sprintf("%.0f%% (%s)", st.UsagePct, st.QuotaSource)
	if st.Usage != nil && !st.Usage.ResetsAt.IsZero() {
		usage += " resets " + localTime(st.Usage.ResetsAt)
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
	for _, k := range config.Keys(config.LimitOverrides{}) {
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
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", cy.ID, cy.Status, localTime(cy.StartedAt), len(cy.Tasks), sum)
	}
	return nil
}
