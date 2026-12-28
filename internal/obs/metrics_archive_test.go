package obs

// touchArchive gives every archive metric a value, so that it is gathered.
func touchArchive(m *Metrics) {
	m.ArchiveSyncs.WithLabelValues("issue", "ok").Inc()
	m.ArchiveVersions.WithLabelValues("issue").Inc()
	m.ArchiveAssetBytes.Add(1)
	m.ArchiveRemovedBytes.Add(1)
	m.StorageArchive.WithLabelValues("live").Set(1)
}
