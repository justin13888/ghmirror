package obs

import "github.com/prometheus/client_golang/prometheus"

// LFSMetrics are the metrics of the Git LFS objects: fetching, storing and
// removing them (lfs), their volume (retention) and serving them (githttp).
type LFSMetrics struct {
	// LFSObjects and LFSBytes are what is stored, each object once (lfs).
	LFSObjects prometheus.Gauge
	LFSBytes   prometheus.Gauge
	// LFSMissing is the number of references to objects that are not
	// stored, by why (lfs).
	LFSMissing *prometheus.GaugeVec
	// LFSScans counts searches of a repository's history for LFS pointers
	// by outcome (lfs).
	LFSScans *prometheus.CounterVec
	// LFSFetches counts objects asked of upstream by outcome, and
	// LFSFetchedBytes the bytes stored from them (lfs).
	LFSFetches      *prometheus.CounterVec
	LFSFetchedBytes prometheus.Counter
	// LFSRemovedObjects and LFSRemovedBytes count what retention removed
	// (lfs).
	LFSRemovedObjects prometheus.Counter
	LFSRemovedBytes   prometheus.Counter
	// LFSDiskFree, LFSDiskTotal and LFSDiskProbeErrors describe the volume
	// the objects are on (retention).
	LFSDiskFree        prometheus.Gauge
	LFSDiskTotal       prometheus.Gauge
	LFSDiskProbeErrors prometheus.Counter
	// LFSRequests counts requests of LFS clients by operation and outcome
	// (githttp).
	LFSRequests *prometheus.CounterVec
}

func (m *Metrics) registerLFS() {
	m.LFSObjects = m.gauge("ghmirror_lfs_objects",
		"Git LFS objects stored, each counted once however many repositories reference it.")
	m.LFSBytes = m.gauge("ghmirror_lfs_stored_bytes",
		"Bytes of the Git LFS objects stored.")
	m.LFSMissing = m.gaugeVec("ghmirror_lfs_missing_objects",
		"Git LFS objects referenced by a repository and not stored, by reason (pending, too_large, budget, disk, error).", "reason")
	m.LFSScans = m.counterVec("ghmirror_lfs_scans_total",
		"Searches of new history for Git LFS pointers by outcome (ok, error).", "outcome")
	m.LFSFetches = m.counterVec("ghmirror_lfs_fetches_total",
		"Git LFS objects asked of upstream by outcome (ok, error, canceled).", "outcome")
	m.LFSFetchedBytes = m.counter("ghmirror_lfs_fetched_bytes_total",
		"Bytes of Git LFS objects fetched from upstream and stored.")
	m.LFSRemovedObjects = m.counter("ghmirror_lfs_removed_objects_total",
		"Git LFS objects removed because no mirrored history references them any more.")
	m.LFSRemovedBytes = m.counter("ghmirror_lfs_removed_bytes_total",
		"Bytes freed by removing Git LFS objects.")
	m.LFSDiskFree = m.gauge("ghmirror_lfs_disk_free_bytes",
		"Free bytes on the volume of the Git LFS objects, as its guard last measured them.")
	m.LFSDiskTotal = m.gauge("ghmirror_lfs_disk_total_bytes",
		"Capacity of the volume of the Git LFS objects in bytes, as its guard last measured it.")
	m.LFSDiskProbeErrors = m.counter("ghmirror_lfs_disk_probe_errors_total",
		"Failed attempts to measure the volume of the Git LFS objects.")
	m.LFSRequests = m.counterVec("ghmirror_lfs_requests_total",
		"Requests of Git LFS clients by operation (batch, download) and outcome (ok, not_found, refused, unsynced, busy, canceled, error).", "operation", "outcome")
}
