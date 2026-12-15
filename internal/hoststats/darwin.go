//go:build darwin

package hoststats

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/joaovescudero/drover/internal/protocol"
)

type cpuState struct{}

func readHost(ctx context.Context, st *protocol.HostStats, _ *cpuState) {
	// top's first sample is since boot; the second (1s later) is current.
	if v, ok := parseTopCPU(run(ctx, "top", "-l", "2", "-n", "0", "-s", "1")); ok {
		st.CPUPct = pct(v)
	}
	if f := strings.Fields(strings.Trim(strings.TrimSpace(run(ctx, "sysctl", "-n", "vm.loadavg")), "{}")); len(f) > 0 {
		st.Load1, _ = strconv.ParseFloat(f[0], 64)
	}
	total, _ := strconv.ParseUint(strings.TrimSpace(run(ctx, "sysctl", "-n", "hw.memsize")), 10, 64)
	if total > 0 {
		st.MemTotal = total
		if used := parseVMStat(run(ctx, "vm_stat")); used > 0 && used <= total {
			st.MemUsed = used
		}
	}
	st.Battery = parsePmset(run(ctx, "pmset", "-g", "batt"))
}

var topCPURe = regexp.MustCompile(`CPU usage: [\d.]+% user, [\d.]+% sys, ([\d.]+)% idle`)

// parseTopCPU returns the busy % of the last "CPU usage" line.
func parseTopCPU(s string) (float64, bool) {
	m := topCPURe.FindAllStringSubmatch(s, -1)
	if len(m) == 0 {
		return 0, false
	}
	idle, err := strconv.ParseFloat(m[len(m)-1][1], 64)
	if err != nil {
		return 0, false
	}
	return 100 - idle, true
}

var (
	pageSizeRe = regexp.MustCompile(`page size of (\d+) bytes`)
	vmLineRe   = regexp.MustCompile(`^"?([^":]+)"?:\s+(\d+)\.?$`)
)

// parseVMStat returns memory used the way Activity Monitor counts it:
// app memory (anonymous - purgeable) + wired + compressed.
func parseVMStat(s string) uint64 {
	ps := uint64(4096)
	if m := pageSizeRe.FindStringSubmatch(s); m != nil {
		ps, _ = strconv.ParseUint(m[1], 10, 64)
	}
	v := map[string]uint64{}
	for _, line := range strings.Split(s, "\n") {
		if m := vmLineRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			n, _ := strconv.ParseUint(m[2], 10, 64)
			v[m[1]] = n
		}
	}
	app := v["Anonymous pages"]
	if p := v["Pages purgeable"]; p < app {
		app -= p
	}
	if app == 0 {
		app = v["Pages active"]
	}
	return (app + v["Pages wired down"] + v["Pages occupied by compressor"]) * ps
}

var battRe = regexp.MustCompile(`(\d+)%;\s*([^;]+);\s*(\S+)?`)

// parsePmset reads `pmset -g batt`; nil when the host has no battery.
func parsePmset(s string) *protocol.Battery {
	if !strings.Contains(s, "InternalBattery") {
		return nil
	}
	m := battRe.FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	p, _ := strconv.ParseFloat(m[1], 64)
	state := strings.TrimSpace(m[2])
	b := &protocol.Battery{Pct: p, OnAC: strings.Contains(s, "'AC Power'"), Charging: state == "charging" || state == "finishing charge"}
	if r := m[3]; strings.Contains(r, ":") && r != "0:00" {
		b.Remaining = r
	}
	return b
}
