//go:build unix

// Package retention keeps the data volume within bounds: the disk guard
// that pauses fetching when space runs low, and the pass that expires
// archived history and removes long-orphaned repositories (docs/spec/05-retention.md).
package retention

import (
	"fmt"
	"log/slog"
	"sync"
	"syscall"

	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/obs"
)

// PauseReason is the value of the paused metric's reason label while the
// guard is tripped.
const PauseReason = "disk"

// PauseUnknown is the reason while the guard is tripped because the volume
// could not be measured even once.
const PauseUnknown = "disk_unknown"

// Probe measures the volume holding path: bytes available to this process
// and bytes in total.
type Probe func(path string) (free, total uint64, err error)

// Statfs is the real Probe.
func Statfs(path string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, fmt.Errorf("retention: statfs %s: %w", path, err)
	}
	block := uint64(st.Bsize) //nolint:gosec,unconvert // G115: a block size is positive; the field's type varies by OS
	// Bavail, not Bfree: blocks reserved for root are not ours to fill.
	return uint64(st.Bavail) * block, uint64(st.Blocks) * block, nil //nolint:unconvert // the fields' types vary by OS
}

// GuardOptions configures a Guard. Path is required.
type GuardOptions struct {
	// Path is the data directory.
	Path string
	// MinFree is the threshold; its zero value disables the guard.
	MinFree config.MinFree
	// Probe measures the volume; Statfs when nil.
	Probe   Probe
	Logger  *slog.Logger
	Metrics *obs.Metrics
}

// Guard is the disk guard: tripped while free space is below MinFree.
// Nothing is latched, so it clears by itself when space returns. It is safe
// for concurrent use.
type Guard struct {
	path    string
	minFree config.MinFree
	probe   Probe
	log     *slog.Logger
	metrics *obs.Metrics

	mu      sync.Mutex
	tripped bool
	// measured is true once a measurement has succeeded; unknown is true
	// while the guard is tripped only because none ever has.
	measured bool
	unknown  bool
	free     uint64
	total    uint64
}

// NewGuard returns a guard that has not measured anything yet and is not
// tripped.
func NewGuard(opts GuardOptions) *Guard {
	g := &Guard{path: opts.Path, minFree: opts.MinFree, probe: opts.Probe, log: opts.Logger, metrics: opts.Metrics}
	if g.probe == nil {
		g.probe = Statfs
	}
	if g.log == nil {
		g.log = obs.Discard()
	}
	if g.metrics == nil {
		g.metrics = obs.NewMetrics()
	}
	g.metrics.Paused.WithLabelValues(PauseReason).Set(0)
	g.metrics.Paused.WithLabelValues(PauseUnknown).Set(0)
	return g
}

// Check measures the volume, reports whether the guard is tripped, and
// logs a failed measurement. The scheduler calls it once per cycle.
//
// When the measurement fails the previous answer stands: a statfs error is
// no evidence that space ran out or came back. When there is no previous
// answer (the very first measurement failed) an enabled guard is tripped,
// with PauseUnknown as the reason: a backup tool that cannot tell how full
// its disk is must not fill it.
func (g *Guard) Check() bool { return g.measure(true) }

// Recheck is Check without the log line for a failed measurement (the
// metric still counts it): the workers call it before every fetch.
func (g *Guard) Recheck() bool { return g.measure(false) }

func (g *Guard) measure(logFailure bool) bool {
	free, total, err := g.probe(g.path)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		g.metrics.DiskProbeErrors.Inc()
		if logFailure {
			g.log.Warn("disk guard: cannot measure the data volume", "error", err.Error(), "measured_before", g.measured)
		}
		if !g.measured && g.minFree != (config.MinFree{}) {
			g.tripped, g.unknown = true, true
			g.metrics.Paused.WithLabelValues(PauseUnknown).Set(1)
		}
		return g.tripped
	}
	g.free, g.total = free, total
	g.metrics.DiskFree.Set(float64(free))
	g.metrics.DiskTotal.Set(float64(total))
	tripped := g.minFree.Below(free, total)
	if tripped != g.tripped || g.unknown {
		if tripped {
			g.log.Warn("disk guard tripped: fetching and maintenance are paused", "free_bytes", free, "total_bytes", total)
		} else {
			g.log.Info("disk guard cleared: fetching resumes", "free_bytes", free, "total_bytes", total)
		}
	}
	g.tripped, g.measured, g.unknown = tripped, true, false
	paused := 0.0
	if tripped {
		paused = 1
	}
	g.metrics.Paused.WithLabelValues(PauseReason).Set(paused)
	g.metrics.Paused.WithLabelValues(PauseUnknown).Set(0)
	return tripped
}

// Tripped returns the answer of the last measurement without measuring
// again.
func (g *Guard) Tripped() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tripped
}

// Reason returns why the guard is tripped: PauseReason when the volume is
// below the threshold, PauseUnknown when it could never be measured, ""
// when the guard is not tripped.
func (g *Guard) Reason() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case !g.tripped:
		return ""
	case g.unknown:
		return PauseUnknown
	}
	return PauseReason
}

// Usage returns the last measurement.
func (g *Guard) Usage() (free, total uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.free, g.total
}
