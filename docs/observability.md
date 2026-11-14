# Observability

What ghmirror reports about itself, and what to alert on. `internal/obs` owns
all of it; a test fails when the metrics table below and the code disagree.

## The ops port

`GHM_OPS_ADDR` (default `:9090`) is a second listener, separate from the
public one. It is **unauthenticated**: expose it to the kubelet and to
Prometheus, never to users. It serves exactly three paths (`GET`/`HEAD`);
everything else is `404`.

| Path | Answers | Use as |
|---|---|---|
| `/healthz` | `200 ok` while the process runs | liveness probe |
| `/readyz` | `200` when every readiness check passes, else `503`; JSON either way | readiness probe |
| `/metrics` | Prometheus text format | scrape target |

```json
{"status":"unavailable","checks":[{"name":"state_db","ok":true},{"name":"public_listener","ok":false,"error":"..."}]}
```

Readiness checks: `state_db` (the state database answers) and
`public_listener` (the public port accepts connections). Each check has 5
seconds. Sync freshness is deliberately not a check: a mirror that is behind
still serves what it has, and taking it out of rotation would only add an
outage. Alert on freshness instead (below).

On SIGTERM or SIGINT the process stops its services in reverse start order
(public server first, ops server last, so probes and a final scrape still
work during the drain), within 20 seconds, then closes the state DB, releases
the writer lock and flushes traces. It exits `0` after a clean shutdown and
`1` if a service failed or did not stop in time.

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

Label values are fixed sets. The `command` label is the git subcommand only
(`fetch`, `ls-remote`, ...); arguments, URLs and repository names never
become label values. `/metrics` also carries the standard Go runtime (`go_*`)
and process (`process_*`) collectors.

## What to alert on

The expressions assume the scrape job is called `ghmirror`.

| Alert | Expression | Means |
|---|---|---|
| Down | `up{job="ghmirror"} == 0` for 5m | The process is gone or the ops port is unreachable. |
| Restarting | `changes(process_start_time_seconds{job="ghmirror"}[1h]) > 2` | Crash loop: read the last `ERROR` log record before each exit. |
| Fetches failing | `sum(rate(ghmirror_git_command_duration_seconds_count{command=~"fetch\|ls-remote",outcome="error"}[15m])) / sum(rate(ghmirror_git_command_duration_seconds_count{command=~"fetch\|ls-remote"}[15m])) > 0.2` for 30m | Upstream, the network or the App's credentials are failing for many repositories. |
| Git being killed | `increase(ghmirror_recovery_removed_files_total{kind=~"lock\|tmp"}[1h]) > 0` | Git children died mid-operation (OOM kill, node eviction, timeout). Nothing is lost; find out what kills them. |
| Maintenance failing | `increase(ghmirror_maintenance_runs_total{outcome="error"}[1d]) > 0` | Repositories are not being repacked; disk use and clone times grow. |
| Volume above 80% | `kubelet_volume_stats_used_bytes{persistentvolumeclaim="ghmirror-data"} / kubelet_volume_stats_capacity_bytes{persistentvolumeclaim="ghmirror-data"} > 0.8` | Grow the volume before the disk guard (`GHM_MIN_FREE`) pauses syncing. Outside Kubernetes use the node exporter's `node_filesystem_avail_bytes`. |
| History rewritten | `increase(ghmirror_sync_ref_changes_total{kind=~"force\|delete"}[1h]) > 50` | Informational: upstream is rewriting or deleting a lot. The old tips are under `refs/ghmirror/archive/` for the retention window. |

<!-- integration:pending-alerts:begin -->
The alerts below need metrics owned by the scheduler, retention, GitHub
client and web packages. The metric names in this block are placeholders
until those packages register theirs; finalise each expression against the
table above when they do, then remove this note.

| Alert | Expression (placeholder metric names) | Means |
|---|---|---|
| No completed cycle | `time() - ghmirror_sync_last_cycle_timestamp_seconds > 900` | Discovery or the worker pool is stuck; nothing is being mirrored. |
| Repositories failing | `ghmirror_repos{status="failing"} > 0` for 1h | Some repositories keep failing; `/-/status` lists them with their last error. |
| Sync paused, disk low | `ghmirror_sync_paused == 1` for 15m | Free space is below `GHM_MIN_FREE`: fetching and maintenance are paused, serving continues. |
| Rate limit nearly exhausted | `ghmirror_github_rate_limit_remaining / ghmirror_github_rate_limit_limit < 0.1` | The App is close to GitHub's API limit; cycles will pause until the reset. |
| Auth failures spiking | `sum(rate(ghmirror_auth_failures_total[5m])) > 1` | Credential guessing, or the identity provider is misbehaving. |
<!-- integration:pending-alerts:end -->

## Traces

OpenTelemetry over OTLP/HTTP, enabled when `OTEL_EXPORTER_OTLP_ENDPOINT` is
set (for example `http://otel-collector:4318`); the other standard
`OTEL_EXPORTER_OTLP_*` variables (headers, timeout, compression) apply.
Without it no spans are recorded. The resource is `service.name=ghmirror`
with `service.version`. Pending spans are flushed at shutdown.

| Span | Attributes |
|---|---|
| `git <command>` | `git.command`, `git.exit_code` |

Spans never carry git arguments, output, URLs with credentials or tokens.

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

Each git child is logged at `debug` with its subcommand, outcome, exit code
and duration. Records worth knowing:

- `another ghmirror process holds the writer lock: serving read-only` (warn):
  this process serves but does not sync; exactly one process should be the
  writer.
- `startup recovery done`, `all services started`, `shutdown requested`,
  `ghmirror stopped` (info): the lifecycle of a healthy run.
- `stopping because a service failed`, `shutdown deadline exceeded`,
  `ghmirror stopped with errors` (error): why the process exited non-zero.
