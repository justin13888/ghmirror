package obs

import "github.com/prometheus/client_golang/prometheus"

// SyncMetrics are the metrics of the GitHub client, the scheduler, the disk
// guard and the retention pass. They live in their own file so that packages
// developed side by side do not all edit metrics.go.
type SyncMetrics struct {
	// GitHubRequests counts GitHub API calls by endpoint template and
	// status (github).
	GitHubRequests *prometheus.CounterVec
	// GitHubRequestDuration is observed for every GitHub API call (github).
	GitHubRequestDuration *prometheus.HistogramVec
	// GitHubRateLimitRemaining is the quota the last response reported
	// (github).
	GitHubRateLimitRemaining prometheus.Gauge
	// Discovery counts discovery runs by outcome (sched).
	Discovery *prometheus.CounterVec
	// CycleDuration is observed for every finished sync cycle (sched).
	CycleDuration *prometheus.HistogramVec
	// LastCycle is when the last cycle completed, in Unix seconds (sched).
	LastCycle prometheus.Gauge
	// SyncOutcomes counts repository syncs by outcome (sched).
	SyncOutcomes *prometheus.CounterVec
	// Repos is the number of repositories in each status (sched).
	Repos *prometheus.GaugeVec
	// Paused is 1 while syncing is paused for the reason (sched, retention).
	Paused *prometheus.GaugeVec
	// DiskFree and DiskTotal describe the data volume (retention).
	DiskFree  prometheus.Gauge
	DiskTotal prometheus.Gauge
	// DiskProbeErrors counts failed measurements of the volume (retention).
	DiskProbeErrors prometheus.Counter
	// RetentionPasses counts retention passes by outcome (retention).
	RetentionPasses *prometheus.CounterVec
	// RemovedRepos counts repositories removed past the window (retention).
	RemovedRepos prometheus.Counter
	// RemovedRepoBytes counts the disk bytes those removals freed
	// (retention).
	RemovedRepoBytes prometheus.Counter
	// StorageGit and StorageLFS are what the mirrors take on disk by kind,
	// as last measured (sched).
	StorageGit *prometheus.GaugeVec
	StorageLFS *prometheus.GaugeVec
	// StorageMeasurements counts measurements of a repository by outcome,
	// and StorageUnmeasured is the number that wait for their first (sched).
	StorageMeasurements *prometheus.CounterVec
	StorageUnmeasured   prometheus.Gauge
}

func (m *Metrics) registerSync() {
	m.GitHubRequests = m.counterVec("ghmirror_github_api_requests_total",
		"GitHub API calls by endpoint template and HTTP status (error when no response arrived).", "endpoint", "status")
	m.GitHubRequestDuration = m.histogram("ghmirror_github_api_request_duration_seconds",
		"Duration of GitHub API calls by endpoint template.",
		[]float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}, "endpoint")
	m.GitHubRateLimitRemaining = m.gauge("ghmirror_github_rate_limit_remaining",
		"GitHub API quota left, as reported by the most recent response.")
	m.Discovery = m.counterVec("ghmirror_discovery_runs_total",
		"Repository discovery runs by outcome (complete, incomplete).", "outcome")
	m.CycleDuration = m.histogram("ghmirror_sync_cycle_duration_seconds",
		"Duration of sync cycles, from discovery until the last repository dispatched by the cycle finished.",
		[]float64{0.5, 2, 10, 30, 120, 600, 1800, 7200})
	m.LastCycle = m.gauge("ghmirror_sync_last_completed_cycle_timestamp_seconds",
		"Unix time the last sync cycle completed with a complete discovery and without being paused.")
	m.SyncOutcomes = m.counterVec("ghmirror_sync_repo_outcomes_total",
		"Repository syncs by outcome (ok, error, skipped, canceled).", "outcome")
	m.Repos = m.gaugeVec("ghmirror_repos",
		"Repositories by status (pending, ok, failing, orphaned, suspended, skipped, expired).", "status")
	m.Paused = m.gaugeVec("ghmirror_sync_paused",
		"Whether syncing is paused (1) for the reason (disk, disk_unknown, rate_limit).", "reason")
	m.DiskFree = m.gauge("ghmirror_disk_free_bytes",
		"Free bytes on the data volume, as the disk guard last measured them.")
	m.DiskTotal = m.gauge("ghmirror_disk_total_bytes",
		"Capacity of the data volume in bytes, as the disk guard last measured it.")
	m.DiskProbeErrors = m.counter("ghmirror_disk_probe_errors_total",
		"Failed attempts of the disk guard to measure the data volume.")
	m.RetentionPasses = m.counterVec("ghmirror_retention_passes_total",
		"Retention passes by outcome (ok, error).", "outcome")
	m.RemovedRepos = m.counter("ghmirror_retention_removed_repos_total",
		"Repositories removed because they were orphaned or skipped for longer than the retention window.")
	m.RemovedRepoBytes = m.counter("ghmirror_retention_removed_repo_bytes_total",
		"Disk bytes freed by removing repositories past the retention window.")
	m.StorageGit = m.gaugeVec("ghmirror_storage_git_bytes",
		"Disk bytes of the mirrored repositories by kind: live history, retained (only archived history reaches it) and other (indexes, snapshot logs, objects not yet cleaned up).", "kind")
	m.StorageLFS = m.gaugeVec("ghmirror_storage_lfs_bytes",
		"Bytes of the stored Git LFS objects by kind: live, and retained (only archived history references them). Each object counts once.", "kind")
	m.StorageMeasurements = m.counterVec("ghmirror_storage_measurements_total",
		"Measurements of what a repository takes on disk by outcome (ok, error).", "outcome")
	m.StorageUnmeasured = m.gauge("ghmirror_storage_unmeasured_repos",
		"Mirrored repositories whose disk usage has not been measured yet; the storage metrics leave them out.")
}

func (m *Metrics) gaugeVec(name, help string, labels ...string) *prometheus.GaugeVec {
	g := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name, Help: help}, labels)
	m.register(g, name, help, "gauge", labels)
	return g
}
