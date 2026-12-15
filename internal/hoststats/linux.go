//go:build linux

package hoststats

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/joaovescudero/drover/internal/protocol"
)

// cpuState holds the previous /proc/stat totals: CPU % is the busy share
// between two samples.
type cpuState struct{ idle, total uint64 }

func readHost(_ context.Context, st *protocol.HostStats, cs *cpuState) {
	if b, err := os.ReadFile("/proc/stat"); err == nil {
		idle, total := parseProcStat(string(b))
		if cs.total > 0 && total > cs.total {
			st.CPUPct = pct(100 * (1 - float64(idle-cs.idle)/float64(total-cs.total)))
		}
		cs.idle, cs.total = idle, total
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		if f := strings.Fields(string(b)); len(f) > 0 {
			st.Load1, _ = strconv.ParseFloat(f[0], 64)
		}
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		st.MemUsed, st.MemTotal = parseMeminfo(string(b))
	}
	st.Battery = linuxBattery("/sys/class/power_supply")
}

// parseProcStat returns idle (idle+iowait) and total jiffies of the "cpu" line.
func parseProcStat(s string) (idle, total uint64) {
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || f[0] != "cpu" {
			continue
		}
		for i, v := range f[1:] {
			n, _ := strconv.ParseUint(v, 10, 64)
			if i >= 7 { // guest time is already counted in user
				break
			}
			total += n
			if i == 3 || i == 4 {
				idle += n
			}
		}
		return idle, total
	}
	return 0, 0
}

// parseMeminfo returns used (total - available) and total bytes.
func parseMeminfo(s string) (used, total uint64) {
	var avail uint64
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.ParseUint(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			total = n * 1024
		case "MemAvailable:":
			avail = n * 1024
		}
	}
	if total == 0 || avail > total {
		return 0, total
	}
	return total - avail, total
}

// linuxBattery reads the first BAT* supply; AC comes from any "Mains" supply.
func linuxBattery(root string) *protocol.Battery {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	read := func(dir, f string) string {
		b, _ := os.ReadFile(filepath.Join(root, dir, f))
		return strings.TrimSpace(string(b))
	}
	var bat *protocol.Battery
	ac := false
	for _, e := range ents {
		n := e.Name()
		switch read(n, "type") {
		case "Mains":
			if read(n, "online") == "1" {
				ac = true
			}
		case "Battery":
			if bat != nil || read(n, "present") == "0" {
				continue
			}
			c, err := strconv.ParseFloat(read(n, "capacity"), 64)
			if err != nil {
				continue
			}
			status := read(n, "status")
			bat = &protocol.Battery{Pct: c, Charging: status == "Charging", OnAC: status == "Charging" || status == "Full" || status == "Not charging"}
		}
	}
	if bat != nil && ac {
		bat.OnAC = true
	}
	return bat
}
