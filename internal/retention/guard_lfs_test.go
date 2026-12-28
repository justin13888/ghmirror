//go:build unix

package retention

import (
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/obs"
)

// The guard of the LFS volume says whether an object fits above the
// threshold, on metrics of its own.
func TestLFSGuard(t *testing.T) {
	var free uint64 = 500
	var probeErr error
	m := obs.NewMetrics()
	g := NewGuard(GuardOptions{
		Path: "/lfs", MinFree: config.MinFree{Percent: 10}, LFS: true, Metrics: m,
		Probe: func(string) (uint64, uint64, error) { return free, 1000, probeErr },
	})
	for n, want := range map[uint64]bool{0: true, 400: true, 401: false, 500: false, 501: false, 1 << 63: false} {
		if g.Room(n) != want {
			t.Errorf("Room(%d) = %v with 500 of 1000 free and 100 to keep", n, !want)
		}
	}
	free = 99
	if g.Room(0) {
		t.Error("room below the threshold")
	}
	if testutil.ToFloat64(m.LFSDiskFree) != 99 || testutil.ToFloat64(m.LFSDiskTotal) != 1000 || testutil.ToFloat64(m.DiskTotal) != 0 {
		t.Error("the measurement is not on the metrics of the LFS volume")
	}
	if n := testutil.CollectAndCount(m.Paused); n != 0 {
		t.Errorf("the LFS guard reports %d reasons for syncing to pause", n)
	}
	probeErr = errors.New("statfs: input/output error")
	unknown := NewGuard(GuardOptions{
		Path: "/lfs", MinFree: config.MinFree{Percent: 10}, LFS: true, Metrics: m,
		Probe: func(string) (uint64, uint64, error) { return 0, 0, probeErr },
	})
	if unknown.Room(1) || testutil.ToFloat64(m.LFSDiskProbeErrors) == 0 {
		t.Error("room on a volume that was never measured")
	}
	off := NewGuard(GuardOptions{Path: "/lfs", LFS: true, Metrics: m, Probe: func(string) (uint64, uint64, error) { return 5, 1000, nil }})
	if !off.Room(5) || off.Room(6) {
		t.Error("a disabled guard has to let through what fits, and only that")
	}
}
