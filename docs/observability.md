# Observability

What ghmirror reports about itself. `internal/obs` owns all of it; a test
fails when the metrics table below and the code disagree.

## Metrics

Prometheus, served at `/metrics` on the ops port.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `ghmirror_archive_refs_created_total` | counter | | Archive refs created for tips upstream overwrote or deleted. |
| `ghmirror_archive_refs_expired_total` | counter | | Archive refs deleted because they are older than the retention window. |
| `ghmirror_git_command_duration_seconds` | histogram | `command`, `outcome` | Duration of git child processes by git command and outcome (ok, error, canceled). |
| `ghmirror_maintenance_runs_total` | counter | `outcome` | Repository maintenance runs by outcome (ok, error). |
| `ghmirror_recovery_removed_files_total` | counter | `kind` | Stale files removed by crash recovery, by kind (lock, tmp, repo_tmp). |
| `ghmirror_retention_reclaimed_bytes_total` | counter | | Disk bytes reclaimed by repacking after archive refs expired. |
| `ghmirror_snapshot_appends_total` | counter | | Commits appended to repository snapshot logs. |
| `ghmirror_sync_ref_changes_total` | counter | `kind` | Live ref changes applied by sync, by kind (create, update, force, delete). |
| `ghmirror_github_api_requests_total` | counter | `endpoint`, `status` | GitHub API calls by endpoint template and HTTP status (error when no response arrived). |
| `ghmirror_github_api_request_duration_seconds` | histogram | `endpoint` | Duration of GitHub API calls by endpoint template. |
| `ghmirror_github_rate_limit_remaining` | gauge | | GitHub API quota left, as reported by the most recent response. |
| `ghmirror_discovery_runs_total` | counter | `outcome` | Repository discovery runs by outcome (complete, incomplete). |
| `ghmirror_sync_cycle_duration_seconds` | histogram | | Duration of sync cycles, from discovery until the last repository dispatched by the cycle finished. |
| `ghmirror_sync_last_completed_cycle_timestamp_seconds` | gauge | | Unix time the last sync cycle completed with a complete discovery and without being paused. |
| `ghmirror_sync_repo_outcomes_total` | counter | `outcome` | Repository syncs by outcome (ok, error, skipped, canceled). |
| `ghmirror_repos` | gauge | `status` | Repositories by status (pending, ok, failing, orphaned, suspended, skipped, expired). |
| `ghmirror_sync_paused` | gauge | `reason` | Whether syncing is paused (1) for the reason (disk, rate_limit). |
| `ghmirror_disk_free_bytes` | gauge | | Free bytes on the data volume, as the disk guard last measured them. |
| `ghmirror_disk_total_bytes` | gauge | | Capacity of the data volume in bytes, as the disk guard last measured it. |
| `ghmirror_retention_passes_total` | counter | `outcome` | Retention passes by outcome (ok, error). |
| `ghmirror_retention_removed_repos_total` | counter | | Repositories removed because they were orphaned or skipped for longer than the retention window. |
| `ghmirror_retention_removed_repo_bytes_total` | counter | | Disk bytes freed by removing repositories past the retention window. |

Label values are fixed sets. The `command` label is the git subcommand only
(`fetch`, `ls-remote`, ...); arguments, URLs and repository names never
become label values.

Things worth alerting on:

- `time() - ghmirror_sync_last_completed_cycle_timestamp_seconds` growing past
  a few poll intervals: discovery is failing or syncing is paused
  (`ghmirror_sync_paused`, `ghmirror_discovery_runs_total{outcome="incomplete"}`
  say which). `GHM_HEALTHCHECK_PING_URL` reports the same thing to an outside
  monitor.
- `ghmirror_sync_paused{reason="disk"} == 1`: the volume is below `min_free`
  and nothing is being fetched.
- `ghmirror_repos{status="failing"}` or `{status="orphaned"}` above zero for
  long: repositories that are not being backed up.

- `ghmirror_recovery_removed_files_total` increasing: git children are being
  killed while they work (at startup, or before the operation that follows a
  failed one).
- `rate(ghmirror_git_command_duration_seconds_count{outcome="error"}[15m])`
  staying high for `command="fetch"`: upstream or credentials are failing.
- `ghmirror_sync_ref_changes_total{kind="force"}` or `{kind="delete"}`
  spiking: upstream history is being rewritten; the old tips are under
  `refs/ghmirror/archive/` for the retention window.

## Traces

OpenTelemetry over OTLP/HTTP, enabled when `OTEL_EXPORTER_OTLP_ENDPOINT` is
set; the other standard `OTEL_EXPORTER_OTLP_*` variables apply. Without it no
spans are recorded.

| Span | Attributes |
|---|---|
| `git <command>` | `git.command`, `git.exit_code` |
| `sync cycle` | `cycle.id` |
| `repository sync` | `repo.id`, `sync.outcome` |
| `github <METHOD> <endpoint template>` | `github.endpoint`, `http.status_code` |

Spans never carry git arguments or output, URLs with IDs in them, or tokens.
Repository syncs and GitHub API calls are children of their cycle's span.

## Logs

JSON on stderr, one object per line (`log/slog`), at `GHM_LOG_LEVEL` and
above. A record logged inside a span has `trace_id`; records about one
repository have `repo_id`; every record the scheduler writes has the
`cycle_id` of its cycle. Each git child is logged at `debug` with its
subcommand, outcome, exit code and duration, never its arguments; each GitHub
API call with its endpoint template and status.
