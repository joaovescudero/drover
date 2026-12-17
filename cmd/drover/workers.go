package main

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/joaovescudero/drover/internal/client"
	"github.com/joaovescudero/drover/internal/config"
	"github.com/joaovescudero/drover/internal/protocol"
)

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
	return localTime(t)
}

func workersCLI(ctx context.Context, c *client.Client, tw *tabwriter.Writer, id string, args []string) error {
	return settingsEditor[protocol.Worker, protocol.WorkerSettings]{
		kind: "workers", yaml: "worker.yaml", path: client.Pathf("/api/workers/%s/settings", id),
		find: findByID(ctx, c, "/api/workers", "worker", id, func(w protocol.Worker) string { return w.ID }),
		get:  func(w *protocol.Worker) protocol.WorkerSettings { return w.Settings },
		set: func(ws *protocol.WorkerSettings, _ *protocol.Worker, k, v string) error {
			return setWorkerKey(ws, k, v)
		},
		print: func(w *protocol.Worker) { printWorker(tw, w) },
	}.run(ctx, c, args)
}

func printWorker(tw *tabwriter.Writer, w *protocol.Worker) {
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
		state = "saved " + localTime(w.Settings.UpdatedAt)
		if !w.Applied {
			state += ", not applied yet (worker offline or older)"
		}
	}
	fmt.Fprintf(tw, "overrides\t%s\n", state)
	fmt.Fprintf(tw, "version\t%s (server %s)\nupdate\t%s\n", dash(w.Version), dash(w.ServerVersion), updateLine(*w))
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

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
		return config.UnsetKey(ws, k)
	}
	if k == "projects" && v == "all" {
		v = ""
	}
	return config.SetKey(ws, k, v)
}
