package obs

import (
	"errors"
	"fmt"
	"sort"

	"github.com/prometheus/client_golang/prometheus"
)

// MetricInfo describes one registered metric family.
type MetricInfo struct {
	Name   string
	Help   string
	Type   string
	Labels []string
}

// Metrics owns the Prometheus registry and every metric ghmirror emits.
// Packages receive a *Metrics and use the fields they own; nothing registers
// a metric anywhere else, so Catalog is complete by construction.
type Metrics struct {
	reg   *prometheus.Registry
	infos []MetricInfo
	errs  []error

	// GitCommandDuration is observed by gitx for every git child process.
	GitCommandDuration *prometheus.HistogramVec
	// RefChanges counts applied live ref changes by kind (mirror).
	RefChanges *prometheus.CounterVec
	// ArchiveRefsCreated counts archive refs written during sync (mirror).
	ArchiveRefsCreated prometheus.Counter
	// ArchiveRefsExpired counts archive refs removed by retention (mirror).
	ArchiveRefsExpired prometheus.Counter
	// ReclaimedBytes counts disk bytes freed by retention (mirror).
	ReclaimedBytes prometheus.Counter
	// SnapshotAppends counts commits added to snapshot logs (mirror).
	SnapshotAppends prometheus.Counter
	// RecoveredFiles counts stale files removed by recovery (mirror).
	RecoveredFiles *prometheus.CounterVec
	// Maintenance counts maintenance runs by outcome (mirror).
	Maintenance *prometheus.CounterVec

	HTTPMetrics
	// TokenIntrospections counts questions to the identity provider about
	// machine tokens by outcome (auth).
	TokenIntrospections *prometheus.CounterVec
	// Writer is 1 in the process that holds the single-writer lock and 0
	// in one that serves read-only (cli).
	Writer prometheus.Gauge

	// SyncMetrics are defined in metrics_sync.go.
	SyncMetrics

	// LFSMetrics are defined in metrics_lfs.go.
	LFSMetrics
	ArchiveMetrics
}

// NewMetrics creates a fresh registry with every ghmirror metric registered.
func NewMetrics() *Metrics {
	m := &Metrics{reg: prometheus.NewRegistry()}
	m.GitCommandDuration = m.histogram("ghmirror_git_command_duration_seconds",
		"Duration of git child processes by git command and outcome (ok, error, canceled).",
		[]float64{0.005, 0.02, 0.1, 0.5, 2, 10, 60, 300, 1800}, "command", "outcome")
	m.RefChanges = m.counterVec("ghmirror_sync_ref_changes_total",
		"Live ref changes applied by sync, by kind (create, update, force, delete).", "kind")
	m.ArchiveRefsCreated = m.counter("ghmirror_archive_refs_created_total",
		"Archive refs created for tips upstream overwrote or deleted.")
	m.ArchiveRefsExpired = m.counter("ghmirror_archive_refs_expired_total",
		"Archive refs deleted because they are older than the retention window.")
	m.ReclaimedBytes = m.counter("ghmirror_retention_reclaimed_bytes_total",
		"Disk bytes reclaimed by repacking after archive refs expired.")
	m.SnapshotAppends = m.counter("ghmirror_snapshot_appends_total",
		"Commits appended to repository snapshot logs.")
	m.RecoveredFiles = m.counterVec("ghmirror_recovery_removed_files_total",
		"Stale files removed by crash recovery, by kind (lock, tmp, repo_tmp).", "kind")
	m.Maintenance = m.counterVec("ghmirror_maintenance_runs_total",
		"Repository maintenance runs by outcome (ok, error).", "outcome")
	m.registerHTTP()
	m.TokenIntrospections = m.counterVec("ghmirror_token_introspections_total",
		"Questions to the identity provider about machine tokens by outcome (accepted, refused, error).", "outcome")
	for _, outcome := range []string{"accepted", "refused", "error"} {
		// Present from the start, so that the first error is an increase.
		m.TokenIntrospections.WithLabelValues(outcome)
	}
	m.Writer = m.gauge("ghmirror_writer",
		"Whether this process holds the single-writer lock and mirrors (1) or serves read-only (0).")
	m.registerSync()
	m.registerLFS()
	m.registerArchive()
	return m
}

// Err reports a metric that could not be registered. The set is fixed and
// the registry fresh, so this is nil unless two definitions above collide;
// a test checks it.
func (m *Metrics) Err() error { return errors.Join(m.errs...) }

// Registry returns the registry for the /metrics handler.
func (m *Metrics) Registry() *prometheus.Registry { return m.reg }

// List returns every registered metric sorted by name.
func (m *Metrics) List() []MetricInfo {
	out := make([]MetricInfo, len(m.infos))
	copy(out, m.infos)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Catalog lists the name and help of every metric ghmirror registers. The
// documentation test diffs it against docs/observability.md.
func Catalog() []MetricInfo {
	return NewMetrics().List()
}

func (m *Metrics) register(c prometheus.Collector, name, help, typ string, labels []string) {
	if err := m.reg.Register(c); err != nil {
		m.errs = append(m.errs, fmt.Errorf("obs: register %s: %w", name, err))
		return
	}
	m.infos = append(m.infos, MetricInfo{Name: name, Help: help, Type: typ, Labels: labels})
}

func (m *Metrics) counter(name, help string) prometheus.Counter {
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: name, Help: help})
	m.register(c, name, help, "counter", nil)
	return c
}

func (m *Metrics) gauge(name, help string) prometheus.Gauge {
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: name, Help: help})
	m.register(g, name, help, "gauge", nil)
	return g
}

func (m *Metrics) counterVec(name, help string, labels ...string) *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, labels)
	m.register(c, name, help, "counter", labels)
	return c
}

func (m *Metrics) histogram(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
	h := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: name, Help: help, Buckets: buckets}, labels)
	m.register(h, name, help, "histogram", labels)
	return h
}
