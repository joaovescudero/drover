package hoststats

import (
	"context"
	"os"
	"testing"
)

func TestSampleThisHost(t *testing.T) {
	dir, _ := os.Getwd()
	s := &Sampler{DiskPath: dir}
	st := s.Sample(context.Background())
	if st.Cores <= 0 || st.DiskTotal == 0 || st.DiskUsed > st.DiskTotal {
		t.Fatalf("bad reading: %+v", st)
	}
	t.Logf("%+v cpu=%v bat=%+v", st, st.CPUPct, st.Battery)
}
