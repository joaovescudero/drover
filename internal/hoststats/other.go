//go:build !linux && !darwin

package hoststats

import (
	"context"

	"github.com/joaovescudero/drover/internal/protocol"
)

type cpuState struct{}

func disk(string) (uint64, uint64) { return 0, 0 }

func readHost(context.Context, *protocol.HostStats, *cpuState) {}
