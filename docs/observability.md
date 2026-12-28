# Observability

What ghmirror reports about itself and what to alert on. Settings are named
by their environment variable; the chart value is the same name in camel
case (`GHM_MIN_FREE` is `minFree`).

With the chart and the Prometheus Operator nothing here has to be written by
hand:

| Chart value | Effect |
|---|---|
| `serviceMonitor.enabled` | Scrape the ops port (job `ghmirror`); `serviceMonitor.labels` for your Prometheus' selector |
| `prometheusRule.enabled` | Install every alert below; `prometheusRule.labels` likewise |
| `prometheusRule.alertLabels` | Extra labels on every alert, for routing |
| `prometheusRule.cycleStaleSeconds` | Threshold of `GhmirrorNoCompletedCycle`; default three poll intervals, at least 900 |
| `networkPolicy.opsFrom` | Who may reach the ops port when `networkPolicy.enabled`; must name Prometheus |
| `otlp.endpoint` | Send traces |
| `healthcheckPingUrl` | Requested after every completed sync cycle: a dead man's switch outside the cluster |

## The ops port

`GHM_OPS_ADDR` (default `:9090`; in the chart the Service `<release>-ops`) is
a second listener, separate from the public one. It is **unauthenticated**:
expose it to the kubelet and to Prometheus, never to users. It serves three
paths and nothing else.

| Path | Answers | Use as |
|---|---|---|
| `/healthz` | `200 ok` while the process runs | liveness probe |
| `/readyz` | `200` when every readiness check passes, else `503`; JSON either way | readiness probe |
| `/metrics` | Prometheus text format | scrape target |

```json
{"status":"unavailable","checks":[{"name":"state_db","ok":true},{"name":"public_listener","ok":false,"error":"..."}]}
```

Readiness checks: `startup` (every service has started), `state_db` (the
state database answers) and `public_listener` (the public port accepts
connections). Sync freshness is deliberately not one: a mirror that is
behind still serves what it has. `/healthz` answers from the first moment,
also while startup recovery runs.

Exactly one process mirrors: the one holding the writer lock
(`ghmirror_writer 1`). A process that cannot get the lock within 60 seconds
serves read-only (`ghmirror_writer 0`) and exits as soon as the lock is
free, to be restarted as the writer. The process exits `0` after a clean
shutdown and `1` if a service failed or did not stop within 20 seconds.

## Metrics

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
| `ghmirror_writer` | gauge | | Whether this process holds the single-writer lock and mirrors (1) or serves read-only (0). |
| `ghmirror_github_api_requests_total` | counter | `endpoint`, `status` | GitHub API calls by endpoint template and HTTP status (error when no response arrived). |
| `ghmirror_github_api_request_duration_seconds` | histogram | `endpoint` | Duration of GitHub API calls by endpoint template. |
| `ghmirror_github_rate_limit_remaining` | gauge | | GitHub API quota left, as reported by the most recent response. |
| `ghmirror_discovery_runs_total` | counter | `outcome` | Repository discovery runs by outcome (complete, incomplete). |
| `ghmirror_sync_cycle_duration_seconds` | histogram | | Duration of sync cycles, from discovery until the last repository dispatched by the cycle finished. |
| `ghmirror_sync_last_completed_cycle_timestamp_seconds` | gauge | | Unix time the last sync cycle completed with a complete discovery and without being paused. |
| `ghmirror_sync_repo_outcomes_total` | counter | `outcome` | Repository syncs by outcome (ok, error, skipped, canceled). |
| `ghmirror_repos` | gauge | `status` | Repositories by status (pending, ok, failing, orphaned, suspended, skipped, expired). |
| `ghmirror_sync_paused` | gauge | `reason` | Whether syncing is paused (1) for the reason (disk, disk_unknown, rate_limit). |
| `ghmirror_disk_free_bytes` | gauge | | Free bytes on the data volume, as the disk guard last measured them. |
| `ghmirror_disk_total_bytes` | gauge | | Capacity of the data volume in bytes, as the disk guard last measured it. |
| `ghmirror_disk_probe_errors_total` | counter | | Failed attempts of the disk guard to measure the data volume. |
| `ghmirror_retention_passes_total` | counter | `outcome` | Retention passes by outcome (ok, error). |
| `ghmirror_retention_removed_repos_total` | counter | | Repositories removed because they were orphaned or skipped for longer than the retention window. |
| `ghmirror_retention_removed_repo_bytes_total` | counter | | Disk bytes freed by removing repositories past the retention window. |
| `ghmirror_storage_git_bytes` | gauge | `kind` | Disk bytes of the mirrored repositories by kind: live history, retained (only archived history reaches it) and other (indexes, snapshot logs, objects not yet cleaned up). |
| `ghmirror_storage_lfs_bytes` | gauge | `kind` | Bytes of the stored Git LFS objects by kind: live, and retained (only archived history references them). Each object counts once. |
| `ghmirror_storage_archive_bytes` | gauge | `kind` | Bytes of the archived issues, pull requests and releases by kind: live, and retained (upstream has changed or deleted them). |
| `ghmirror_storage_measurements_total` | counter | `outcome` | Measurements of what a repository takes on disk by outcome (ok, error). |
| `ghmirror_storage_unmeasured_repos` | gauge | | Mirrored repositories whose disk usage has not been measured yet; the storage metrics leave them out. |
| `ghmirror_auth_failures_total` | counter | `kind` | Refused authentication attempts by kind (callback, credential, session, csrf, rate_limited). |
| `ghmirror_token_introspections_total` | counter | `outcome` | Questions to the identity provider about machine tokens by outcome (accepted, refused, error). |
| `ghmirror_http_requests_total` | counter | `route`, `code` | Requests on the public port by route template and status code. |
| `ghmirror_http_request_duration_seconds` | histogram | `route` | Duration of requests on the public port by route template. |
| `ghmirror_render_fallbacks_total` | counter | `kind` | READMEs and files shown as plain text because rendering was refused, busy or over its time budget, by kind (markdown, highlight). |
| `ghmirror_upload_pack_in_flight` | gauge | | Smart-HTTP git children currently running. |
| `ghmirror_upload_pack_slots` | gauge | | Smart-HTTP git children that may run at once; further requests get 503. |
| `ghmirror_upload_pack_requests_total` | counter | `outcome` | Smart-HTTP requests by outcome (ok, error, canceled, busy, forbidden, unsynced). |
| `ghmirror_lfs_objects` | gauge | | Git LFS objects stored, each counted once however many repositories reference it. |
| `ghmirror_lfs_stored_bytes` | gauge | | Bytes of the Git LFS objects stored. |
| `ghmirror_lfs_missing_objects` | gauge | `reason` | Git LFS objects referenced by a repository and not stored, by reason (pending, too_large, budget, disk, error). |
| `ghmirror_lfs_scans_total` | counter | `outcome` | Searches of new history for Git LFS pointers by outcome (ok, error). |
| `ghmirror_lfs_fetches_total` | counter | `outcome` | Git LFS objects asked of upstream by outcome (ok, error, canceled). |
| `ghmirror_lfs_fetched_bytes_total` | counter | | Bytes of Git LFS objects fetched from upstream and stored. |
| `ghmirror_lfs_removed_objects_total` | counter | | Git LFS objects removed because no mirrored history references them any more. |
| `ghmirror_lfs_removed_bytes_total` | counter | | Bytes freed by removing Git LFS objects. |
| `ghmirror_lfs_disk_free_bytes` | gauge | | Free bytes on the volume of the Git LFS objects, as its guard last measured them. |
| `ghmirror_lfs_disk_total_bytes` | gauge | | Capacity of the volume of the Git LFS objects in bytes, as its guard last measured it. |
| `ghmirror_lfs_disk_probe_errors_total` | counter | | Failed attempts to measure the volume of the Git LFS objects. |
| `ghmirror_lfs_requests_total` | counter | `operation`, `outcome` | Requests of Git LFS clients by operation (batch, download) and outcome (ok, not_found, refused, unsynced, busy, canceled, error). |

| `ghmirror_archive_syncs_total` | counter | `kind`, `outcome` | Reads of a repository's issues, pull requests or releases by kind (issue, pull, release) and outcome (ok, error, canceled: cut short by a shutdown or GitHub's rate limit). |
| `ghmirror_archive_versions_total` | counter | `kind` | Versions of issues, pull requests and releases stored by kind (issue, pull, release). |
| `ghmirror_archive_asset_bytes_total` | counter | | Bytes of release assets fetched and stored. |
| `ghmirror_archive_removed_bytes_total` | counter | | Bytes freed by removing archived versions and release assets past the retention window. |

The `ghmirror_archive_*` metrics stay absent or at zero while every
`GHM_ARCHIVE_*` is off. There is no alert on them: a repository's page says why
its last read failed, and
`increase(ghmirror_archive_syncs_total{outcome="error"}[1d]) > 0` finds that any did.
The `ghmirror_lfs_*` metrics stay at zero or absent while `GHM_LFS` is off.
The `ghmirror_storage_*` metrics are set by the process that mirrors, after
each sync cycle; a repository is measured at most once an hour. The storage
pages show the same figures by organisation, repository and snapshot.

Label values are fixed sets. The `command` label is the git subcommand only
(`fetch`, `ls-remote`, ...); arguments, URLs and repository names never
become label values. The `route` label is a route template such as
`/{repo}/-/tree/{rev}/{path}` (or `other`), never a request path. `/metrics`
also carries the standard Go runtime (`go_*`) and process (`process_*`)
collectors.

## What to alert on

These are the rules `prometheusRule.enabled` installs, with their names and
severities. The expressions assume the scrape job is called `ghmirror`.

| Alert | Severity | Expression | Means |
|---|---|---|---|
| `GhmirrorDown` | critical | `up{job="ghmirror"} == 0 or absent(up{job="ghmirror"})` for 5m | The process is gone, was never scheduled (a Pending pod, a volume that cannot attach) or the ops port is unreachable. |
| `GhmirrorRestarting` | warning | `changes(process_start_time_seconds{job="ghmirror"}[1h]) > 2` | Crash loop: read the last `ERROR` log record before each exit. |
| `GhmirrorNobodyMirroring` | critical | `max(ghmirror_writer{job="ghmirror"}) == 0` for 10m | Every process serves read-only: the writer lock is held by something that is not mirroring (a stuck old process, a stale lock on a network filesystem). |
| `GhmirrorNoCompletedCycle` | critical | `ghmirror_sync_last_completed_cycle_timestamp_seconds{job="ghmirror"} > 0 and time() - ghmirror_sync_last_completed_cycle_timestamp_seconds{job="ghmirror"} > 900` for 5m, on the writer (`and on (job, instance) ghmirror_writer == 1`) | A cycle completed once, but none has for 15 minutes (three poll intervals if that is longer): discovery is failing or syncing is paused. The next three alerts say which. `GHM_HEALTHCHECK_PING_URL` reports the same to an outside monitor. |
| `GhmirrorNoCycleSinceStart` | warning | `ghmirror_sync_last_completed_cycle_timestamp_seconds{job="ghmirror"} == 0 and on (job, instance) time() - process_start_time_seconds{job="ghmirror"} > 3600` for 5m, on the writer (`ghmirror_writer == 1`) | The gauge is 0 until the first cycle completes, so the alert above stays silent after a start; this one covers a process that has been up for an hour without completing any cycle. |
| `GhmirrorDiscoveryFailing` | warning | `increase(ghmirror_discovery_runs_total{outcome="incomplete"}[30m]) > 3` | GitHub's listings fail or do not add up (an outage, a revoked permission, a suspended App). Known repositories keep syncing; nothing is orphaned meanwhile. The `discovery incomplete` log record names the cause. |
| `GhmirrorSyncPaused` | warning | `max by (reason) (ghmirror_sync_paused{job="ghmirror"}) == 1` for 10m | `disk`: below `GHM_MIN_FREE`, free space or grow the volume. `disk_unknown`: the volume could never be measured. `rate_limit`: GitHub's global limit, normally over within the hour. |
| `GhmirrorFetchesFailing` | warning | `sum(rate(ghmirror_git_command_duration_seconds_count{command=~"fetch\|ls-remote",outcome="error"}[15m])) / sum(rate(ghmirror_git_command_duration_seconds_count{command=~"fetch\|ls-remote"}[15m])) > 0.2` for 30m | Upstream, the network or the App's credentials are failing for many repositories. |
| `GhmirrorRepositoriesFailing` | warning | `ghmirror_repos{status="failing"} > 0` for 2h | Some repositories are not being backed up; the last error on the status page says why. |
| `GhmirrorRateLimitNearlyExhausted` | warning | `ghmirror_github_rate_limit_remaining < 500` for 15m | The App is close to its API quota; raise `GHM_POLL_INTERVAL` or narrow `GHM_INCLUDE`. |
| `GhmirrorHistoryRewritten` | info | `increase(ghmirror_sync_ref_changes_total{kind=~"force\|delete"}[1h]) > 50` | Informational: upstream is rewriting or deleting a lot. The old tips are under `refs/ghmirror/archive/` for the retention window. |
| `GhmirrorPublicPortFailing` | critical | `sum(rate(ghmirror_http_requests_total{code=~"5..",code!="503"}[10m])) / sum(rate(ghmirror_http_requests_total[10m])) > 0.05` for 10m | Pages or clones end in server errors; the `ERROR` and `WARN` log records name the route and the cause. |
| `GhmirrorReadersTurnedAway` | warning | `sum(rate(ghmirror_http_requests_total{code="503"}[10m])) > 0.1` for 10m | The page, download or bundle slots are full: someone is crawling the mirror, or git is slow (check the volume). Machine tokens also get `503` while the identity provider gives no answer: `ghmirror_token_introspections_total{outcome="error"}` rises. |
| `GhmirrorClonesTurnedAway` | warning | `increase(ghmirror_upload_pack_requests_total{outcome="busy"}[15m]) > 0` | Every upload-pack slot is in use; clones get `503` and retry. Usually CI fan-out; shallow or partial clones cost less. |
| `GhmirrorCloneSlotsSaturated` | warning | `ghmirror_upload_pack_in_flight >= (ghmirror_upload_pack_slots > 0)` for 15m | The same, sustained: every slot has been in use for 15 minutes. |
| `GhmirrorClonesFailing` | warning | `sum(rate(ghmirror_upload_pack_requests_total{outcome="error"}[15m])) / sum(rate(ghmirror_upload_pack_requests_total[15m])) > 0.2` for 15m | upload-pack fails for many requests: a damaged mirror, a full disk, or clients sending bad requests. |
| `GhmirrorAuthenticationFailuresSpiking` | warning | `sum(rate(ghmirror_auth_failures_total{kind!="rate_limited"}[10m])) > 1` for 10m | Someone is guessing, or an automation holds a clone credential past its 24 hours or a machine token the provider no longer accepts (`kind="credential"`), or sign-in is broken at the identity provider (`kind="callback"`). |
| `GhmirrorFailuresBeingRateLimited` | info | `increase(ghmirror_auth_failures_total{kind="rate_limited"}[15m]) > 0` | One client keeps presenting bad credentials. Valid sessions and credentials are unaffected. |
| `GhmirrorRenderingFallingBack` | info | `sum(rate(ghmirror_render_fallbacks_total[15m])) > 0.2` for 15m | READMEs or files are shown as plain text: a repository has content the renderers choke on, or the two render slots are saturated. Cosmetic unless it persists. |
| `GhmirrorVolumeNearlyFull` | warning | `kubelet_volume_stats_used_bytes{persistentvolumeclaim="data-ghmirror-0"} / kubelet_volume_stats_capacity_bytes{persistentvolumeclaim="data-ghmirror-0"} > 0.8` for 15m | Grow the volume (`persistence.size`) before the disk guard (`GHM_MIN_FREE`) pauses syncing. With `persistence.existingClaim` the rule selects that claim. |
| `GhmirrorDiskNearlyFull` | warning | `1 - ghmirror_disk_free_bytes / ghmirror_disk_total_bytes > 0.8` for 15m | The same from the disk guard's own measurement; works outside Kubernetes. |
| `GhmirrorDiskCannotBeMeasured` | warning | `increase(ghmirror_disk_probe_errors_total[15m]) > 0` | statfs on the data directory fails. The guard keeps its last answer, or pauses syncing if it never had one. |
| `GhmirrorGitBeingKilled` | warning | `increase(ghmirror_recovery_removed_files_total{kind=~"lock\|tmp"}[1h]) > 0` | Git children died mid-operation (OOM kill, node eviction, timeout). Nothing is lost; find out what kills them. |
| `GhmirrorMaintenanceFailing` | warning | `increase(ghmirror_maintenance_runs_total{outcome="error"}[1d]) > 0` | Repositories are not being repacked; disk use and clone times grow. |
| `GhmirrorRetentionFailing` | warning | `increase(ghmirror_retention_passes_total{outcome="error"}[2d]) > 0` | Some repository could not be expired; superseded history is kept longer than `GHM_RETENTION`. |
| `GhmirrorLfsObjectsMissing` | warning | `sum by (reason) (ghmirror_lfs_missing_objects{reason=~"budget\|disk\|error"}) > 0` for 2h | Git LFS objects are referenced and not mirrored. `budget`: raise `GHM_LFS_MAX_TOTAL`. `disk`: below `GHM_LFS_MIN_FREE`, grow the volume. `error`: GitHub does not deliver them; the repository's page has the last error. Objects over `GHM_LFS_MAX_OBJECT` do not count. |
| `GhmirrorLfsScansFailing` | warning | `increase(ghmirror_lfs_scans_total{outcome="error"}[1d]) > 0` | A repository cannot be searched for LFS pointers: its new objects are not mirrored, and retention removes no object of any repository. |
| `GhmirrorLfsVolumeNearlyFull` | warning | `kubelet_volume_stats_used_bytes{persistentvolumeclaim="ghmirror-lfs"} / kubelet_volume_stats_capacity_bytes{persistentvolumeclaim="ghmirror-lfs"} > 0.8` for 15m | Grow the volume (`lfs.persistence.size`) before new objects have to wait. |

The `GhmirrorLfs` rules are installed with `lfs.enabled`, the last one with
`lfs.persistence.enabled` too.

## Traces

OpenTelemetry over OTLP/HTTP, enabled when `OTEL_EXPORTER_OTLP_ENDPOINT` is
set (for example `http://otel-collector:4318`); the other standard
`OTEL_EXPORTER_OTLP_*` variables (headers, timeout, compression) apply.
Without it no spans are recorded. The resource is `service.name=ghmirror`
with `service.version`. Pending spans are flushed at shutdown.

| Span | Attributes |
|---|---|
| `git <command>` | `git.command`, `git.exit_code` |
| `sync cycle` | `cycle.id` |
| `repository sync` | `repo.id`, `sync.outcome` |
| `github <METHOD> <endpoint template>` | `github.endpoint`, `http.status_code` |
| `HTTP <method> <route template>` | `http.request.method`, `http.route`, `http.response.status_code` |

Spans never carry git arguments, output, URLs with credentials or IDs, or
tokens. Repository syncs and GitHub API calls are children of their cycle's
span.

## Logs

JSON on stderr, one object per line (`log/slog`), at `GHM_LOG_LEVEL`
(`debug`, `info`, `warn`, `error`; default `info`) and above. Nothing else is
written to stderr once `serve` has read its configuration; a configuration
error before that is a single plain line.

| Field | Present |
|---|---|
| `time`, `level`, `msg` | always |
| `trace_id` | when the record was logged inside a span; joins logs to traces |
| `repo_id` | records about one repository (the GitHub repository ID) |
| `cycle_id` | records of one sync cycle |
| `service` | lifecycle records of one service (`ops server`, ...) |
| `error` | the failure, as text; never contains a token or git arguments |

Each request on the public port is logged at `info` as `http request` with
`method`, `route` (the template, such as `/{repo}/-/tree/{rev}/{path}`),
`status`, `duration_ms`, `bytes` and `subject` (the signed-in user's OIDC
subject, empty when anonymous). Refused authentication is logged at `warn`
with its kind and the client address. Paths, query strings, cookies,
credentials and authorization codes are never logged.

Each git child is logged at `debug` with its subcommand, outcome, exit code
and duration; each GitHub API call with its endpoint template and status.
Records worth knowing:

- `another ghmirror process holds the writer lock: serving read-only` (warn):
  this process serves but does not mirror. `the writer lock is free` (error)
  follows when the writer is gone, and the process exits to be restarted.
- `startup recovery done`, `all services started`, `shutdown requested`,
  `ghmirror stopped` (info): the lifecycle of a healthy run.
- `stopping after a failure`, `shutdown deadline exceeded`, `a service is
  still running: keeping the writer lock`, `ghmirror stopped with errors`
  (error): why the process exited non-zero.
- `trace flush failed` (warn): the collector did not take the last spans.
- `opentelemetry error` (warn): the tracing SDK could not export (the
  collector is unreachable or refuses). At most one record a minute;
  `suppressed` counts the ones dropped since the last. Mirroring and serving
  are unaffected. Anything a library prints through Go's `log` package
  arrives the same way, as `library log output`.
