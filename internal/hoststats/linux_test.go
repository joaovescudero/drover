//go:build linux

package hoststats

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseLinux(t *testing.T) {
	idle, total := parseProcStat("cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 1 1 1 1\n")
	if idle != 800 || total != 1000 {
		t.Fatalf("idle=%d total=%d", idle, total)
	}
	used, tot := parseMeminfo("MemTotal:       16000 kB\nMemFree:         1000 kB\nMemAvailable:    4000 kB\n")
	if tot != 16000*1024 || used != 12000*1024 {
		t.Fatalf("used=%d total=%d", used, tot)
	}
	root := t.TempDir()
	w := func(p, v string) {
		os.MkdirAll(filepath.Join(root, filepath.Dir(p)), 0o700)
		os.WriteFile(filepath.Join(root, p), []byte(v+"\n"), 0o600)
	}
	if linuxBattery(root) != nil {
		t.Fatal("no supplies: no battery")
	}
	w("AC/type", "Mains")
	w("AC/online", "1")
	w("BAT0/type", "Battery")
	w("BAT0/capacity", "64")
	w("BAT0/status", "Discharging")
	b := linuxBattery(root)
	if b == nil || b.Pct != 64 || b.Charging || !b.OnAC {
		t.Fatalf("battery = %+v", b)
	}
}
