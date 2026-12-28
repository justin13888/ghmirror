package obs

// touchSync gives every sync metric a sample, so that the registry reports
// its family.
func touchSync(m *Metrics) {
	m.GitHubRequests.WithLabelValues("/app/installations", "200").Inc()
	m.GitHubRequestDuration.WithLabelValues("/app/installations").Observe(0.1)
	m.GitHubRateLimitRemaining.Set(4999)
	m.Discovery.WithLabelValues("complete").Inc()
	m.CycleDuration.WithLabelValues().Observe(1)
	m.LastCycle.Set(1)
	m.SyncOutcomes.WithLabelValues("ok").Inc()
	m.Repos.WithLabelValues("ok").Set(1)
	m.Paused.WithLabelValues("disk").Set(0)
	m.DiskFree.Set(1)
	m.DiskTotal.Set(2)
	m.DiskProbeErrors.Inc()
	m.RetentionPasses.WithLabelValues("ok").Inc()
	m.RemovedRepos.Inc()
	m.RemovedRepoBytes.Add(1)
	m.StorageGit.WithLabelValues("live").Set(1)
	m.StorageLFS.WithLabelValues("live").Set(1)
	m.StorageMeasurements.WithLabelValues("ok").Inc()
	m.StorageUnmeasured.Set(1)
}
