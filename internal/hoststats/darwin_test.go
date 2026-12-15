//go:build darwin

package hoststats

import "testing"

func TestParseDarwin(t *testing.T) {
	top := "Processes: 1\nCPU usage: 10.0% user, 5.0% sys, 85.0% idle\n\nProcesses: 1\nCPU usage: 20.5% user, 9.5% sys, 70.00% idle \n"
	if v, ok := parseTopCPU(top); !ok || v != 30 {
		t.Fatalf("cpu = %v %v, want 30 (second sample)", v, ok)
	}
	vm := `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                               10000.
Pages active:                            300000.
Pages wired down:                        100000.
Pages purgeable:                          20000.
"Translation faults":                  1000000.
Pages occupied by compressor:             50000.
Anonymous pages:                         320000.
`
	if got, want := parseVMStat(vm), uint64(300000+100000+50000)*16384; got != want {
		t.Fatalf("mem = %d, want %d", got, want)
	}
	b := parsePmset("Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1234)\t78%; discharging; 3:12 remaining present: true\n")
	if b == nil || b.Pct != 78 || b.Charging || b.OnAC || b.Remaining != "3:12" {
		t.Fatalf("battery = %+v", b)
	}
	b = parsePmset("Now drawing from 'AC Power'\n -InternalBattery-0 (id=1)\t95%; charging; 0:20 remaining present: true\n")
	if b == nil || !b.Charging || !b.OnAC {
		t.Fatalf("charging = %+v", b)
	}
	if parsePmset("Now drawing from 'AC Power'\n") != nil {
		t.Fatal("desktop Mac has no battery")
	}
}
