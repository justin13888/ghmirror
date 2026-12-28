package obs

// touchLFS gives every LFS metric a sample, so that the registry reports its
// family.
func touchLFS(m *Metrics) {
	m.LFSObjects.Set(1)
	m.LFSBytes.Set(1)
	m.LFSMissing.WithLabelValues("pending").Set(1)
	m.LFSScans.WithLabelValues("ok").Inc()
	m.LFSFetches.WithLabelValues("ok").Inc()
	m.LFSFetchedBytes.Add(1)
	m.LFSRemovedObjects.Inc()
	m.LFSRemovedBytes.Add(1)
	m.LFSDiskFree.Set(1)
	m.LFSDiskTotal.Set(2)
	m.LFSDiskProbeErrors.Inc()
	m.LFSRequests.WithLabelValues("batch", "ok").Inc()
}
