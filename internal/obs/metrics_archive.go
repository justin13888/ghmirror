package obs

import "github.com/prometheus/client_golang/prometheus"

// ArchiveMetrics are the metrics of the archived issues, pull requests and
// releases (archive), and of what they take on disk (sched).
type ArchiveMetrics struct {
	// ArchiveSyncs counts reads of one kind from one repository by outcome.
	ArchiveSyncs *prometheus.CounterVec
	// ArchiveVersions counts the versions stored by kind.
	ArchiveVersions *prometheus.CounterVec
	// ArchiveAssetBytes counts the bytes of release assets stored.
	ArchiveAssetBytes prometheus.Counter
	// ArchiveRemovedBytes counts the bytes retention removed.
	ArchiveRemovedBytes prometheus.Counter
	// StorageArchive is what the archive takes by kind, as last summed up.
	StorageArchive *prometheus.GaugeVec
}

func (m *Metrics) registerArchive() {
	m.ArchiveSyncs = m.counterVec("ghmirror_archive_syncs_total",
		"Reads of a repository's issues, pull requests or releases by kind (issue, pull, release) and outcome (ok, error, canceled: cut short by a shutdown or GitHub's rate limit).", "kind", "outcome")
	m.ArchiveVersions = m.counterVec("ghmirror_archive_versions_total",
		"Versions of issues, pull requests and releases stored by kind (issue, pull, release).", "kind")
	m.ArchiveAssetBytes = m.counter("ghmirror_archive_asset_bytes_total",
		"Bytes of release assets fetched and stored.")
	m.ArchiveRemovedBytes = m.counter("ghmirror_archive_removed_bytes_total",
		"Bytes freed by removing archived versions and release assets past the retention window.")
	m.StorageArchive = m.gaugeVec("ghmirror_storage_archive_bytes",
		"Bytes of the archived issues, pull requests and releases by kind: live, and retained (upstream has changed or deleted them).", "kind")
}
