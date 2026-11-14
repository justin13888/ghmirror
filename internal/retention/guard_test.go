//go:build unix

package retention

import (
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/obs"
)

func TestGuard(t *testing.T) {
	var free, total uint64 = 500, 1000
	var probeErr error
	m := obs.NewMetrics()
	g := NewGuard(GuardOptions{
		Path: "/data", MinFree: config.MinFree{Percent: 10}, Metrics: m,
		Probe: func(path string) (uint64, uint64, error) {
			if path != "/data" {
				t.Errorf("probed %q", path)
			}
			return free, total, probeErr
		},
	})
	paused := func() float64 { return testutil.ToFloat64(m.Paused.WithLabelValues(PauseReason)) }
	if g.Tripped() || paused() != 0 {
		t.Fatal("a new guard is tripped")
	}
	for _, step := range []struct {
		free uint64
		want bool
	}{{500, false}, {100, false}, {99, true}, {0, true}, {99, true}, {100, false}, {1000, false}, {5, true}} {
		free = step.free
		if got := g.Check(); got != step.want || g.Tripped() != step.want {
			t.Fatalf("free=%d: Check = %v, want %v", step.free, got, step.want)
		}
		if f, tot := g.Usage(); f != step.free || tot != 1000 || testutil.ToFloat64(m.DiskFree) != float64(step.free) {
			t.Fatalf("free=%d: Usage = %d/%d", step.free, f, tot)
		}
		if want := map[bool]float64{true: 1, false: 0}[step.want]; paused() != want || testutil.ToFloat64(m.DiskTotal) != 1000 {
			t.Fatalf("free=%d: paused gauge = %v", step.free, paused())
		}
	}
	// A failed measurement changes nothing, in either state; it is counted.
	probeErr, free = errors.New("statfs: input/output error"), 900
	if !g.Check() || !g.Tripped() || g.Reason() != PauseReason {
		t.Fatal("a failed probe cleared the guard")
	}
	probeErr = nil
	if g.Recheck() || g.Reason() != "" {
		t.Fatal("the guard did not clear")
	}
	probeErr, free = errors.New("statfs: input/output error"), 1
	if g.Check() || g.Recheck() {
		t.Fatal("a failed probe tripped the guard")
	}
	if got := testutil.ToFloat64(m.DiskProbeErrors); got != 3 {
		t.Fatalf("probe errors counted = %v, want 3", got)
	}

	// The very first measurement fails: an enabled guard fails closed, under
	// its own reason, until a measurement succeeds; a disabled one stays off.
	var logs strings.Builder
	blind := NewGuard(GuardOptions{
		MinFree: config.MinFree{Percent: 10}, Metrics: m, Logger: obs.NewLogger(&logs, slog.LevelInfo),
		Probe: func(string) (uint64, uint64, error) { return free, 1000, probeErr },
	})
	unknown := func() float64 { return testutil.ToFloat64(m.Paused.WithLabelValues(PauseUnknown)) }
	if !blind.Check() || blind.Reason() != PauseUnknown || unknown() != 1 || paused() != 0 {
		t.Fatalf("first measurement failed: tripped=%v reason=%q", blind.Tripped(), blind.Reason())
	}
	// Check logs the failure, Recheck does not: one line per cycle.
	blind.Recheck()
	if !blind.Recheck() || strings.Count(logs.String(), "cannot measure") != 1 {
		t.Fatalf("log lines for failed probes:\n%s", logs.String())
	}
	probeErr, free = nil, 500
	if blind.Check() || blind.Reason() != "" || unknown() != 0 {
		t.Fatal("the guard did not clear after its first good measurement")
	}
	probeErr = errors.New("statfs: input/output error")
	if blind.Check() {
		t.Fatal("a later failed probe tripped a guard that had measured")
	}
	disabled := NewGuard(GuardOptions{Probe: func(string) (uint64, uint64, error) { return 0, 0, probeErr }})
	if disabled.Check() || disabled.Reason() != "" {
		t.Fatal("a disabled guard tripped on a failed probe")
	}
	probeErr = nil

	// An absolute threshold, and a disabled guard.
	abs := NewGuard(GuardOptions{MinFree: config.MinFree{Bytes: 200}, Probe: func(string) (uint64, uint64, error) { return 199, 1 << 40, nil }})
	off := NewGuard(GuardOptions{Probe: func(string) (uint64, uint64, error) { return 0, 1000, nil }})
	if !abs.Check() || off.Check() {
		t.Fatalf("absolute threshold tripped=%v, disabled guard tripped=%v", abs.Tripped(), off.Tripped())
	}

	// The real probe, on a real directory.
	onDisk := NewGuard(GuardOptions{Path: t.TempDir(), MinFree: config.MinFree{Bytes: 1}})
	onDisk.Check()
	if f, tot := onDisk.Usage(); tot == 0 || f > tot {
		t.Fatalf("statfs of the temporary directory = %d free of %d", f, tot)
	}
	if _, _, err := Statfs(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("statfs of a missing path succeeded")
	}
}
