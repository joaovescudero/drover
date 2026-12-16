package worker

import (
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"sync"
)

var keepAwakeOS = runtime.GOOS == "darwin"

type keepAwake struct {
	mu  sync.Mutex
	cmd *exec.Cmd
}

func (k *keepAwake) set(on bool, log *slog.Logger) {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch {
	case on && k.cmd == nil:
		cmd := exec.Command("caffeinate", "-i", "-s", "-w", strconv.Itoa(os.Getpid()))
		if err := cmd.Start(); err != nil {
			log.Warn("keep awake: caffeinate failed", "err", err)
			return
		}
		k.cmd = cmd
		log.Info("keeping the machine awake while runs execute")
		go func() {
			cmd.Wait()
			k.mu.Lock()
			if k.cmd == cmd {
				k.cmd = nil
			}
			k.mu.Unlock()
		}()
	case !on && k.cmd != nil:
		k.cmd.Process.Kill()
		k.cmd = nil
		log.Info("no executing runs; machine may sleep again")
	}
}
