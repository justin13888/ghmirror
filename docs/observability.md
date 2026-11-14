# Observability

What ghmirror reports about itself. `internal/obs` owns all of it; a test
fails when the metrics table below and the code disagree.

## Metrics

Prometheus, served at `/metrics` on the ops port.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `ghmirror_archive_refs_created_total` | counter | | Archive refs created for tips upstream overwrote or deleted. |
| `ghmirror_archive_refs_expired_total` | counter | | Archive refs deleted because they are older than the retention window. |
| `ghmirror_auth_failures_total` | counter | `kind` | Refused authentication attempts by kind (callback, credential, session, csrf, rate_limited). |
| `ghmirror_git_command_duration_seconds` | histogram | `command`, `outcome` | Duration of git child processes by git command and outcome (ok, error, canceled). |
| `ghmirror_http_request_duration_seconds` | histogram | `route` | Duration of requests on the public port by route template. |
| `ghmirror_http_requests_total` | counter | `route`, `code` | Requests on the public port by route template and status code. |
| `ghmirror_maintenance_runs_total` | counter | `outcome` | Repository maintenance runs by outcome (ok, error). |
| `ghmirror_recovery_removed_files_total` | counter | `kind` | Stale files removed by crash recovery, by kind (lock, tmp, repo_tmp). |
| `ghmirror_retention_reclaimed_bytes_total` | counter | | Disk bytes reclaimed by repacking after archive refs expired. |
| `ghmirror_snapshot_appends_total` | counter | | Commits appended to repository snapshot logs. |
| `ghmirror_sync_ref_changes_total` | counter | `kind` | Live ref changes applied by sync, by kind (create, update, force, delete). |
| `ghmirror_upload_pack_in_flight` | gauge | | Smart-HTTP git children currently running. |
| `ghmirror_upload_pack_requests_total` | counter | `outcome` | Smart-HTTP requests by outcome (ok, error, canceled, busy, forbidden). |

Label values are fixed sets. The `command` label is the git subcommand only
(`fetch`, `ls-remote`, ...); arguments, URLs and repository names never
become label values. The `route` label is a route template from
`docs/spec.md` section 7 (or `other`), never a request path.

Things worth alerting on:

- `ghmirror_recovery_removed_files_total` increasing: git children are being
  killed while they work (at startup, or before the operation that follows a
  failed one).
- `rate(ghmirror_git_command_duration_seconds_count{outcome="error"}[15m])`
  staying high for `command="fetch"`: upstream or credentials are failing.
- `ghmirror_sync_ref_changes_total{kind="force"}` or `{kind="delete"}`
  spiking: upstream history is being rewritten; the old tips are under
  `refs/ghmirror/archive/` for the retention window.
- `ghmirror_auth_failures_total{kind="rate_limited"}` increasing: a client
  keeps presenting bad credentials (often an automation holding a clone
  credential past its 24 hours).
- `ghmirror_upload_pack_requests_total{outcome="busy"}` increasing: clones
  are being turned away at the concurrency limit.

## Traces

OpenTelemetry over OTLP/HTTP, enabled when `OTEL_EXPORTER_OTLP_ENDPOINT` is
set; the other standard `OTEL_EXPORTER_OTLP_*` variables apply. Without it no
spans are recorded.

| Span | Attributes |
|---|---|
| `git <command>` | `git.command`, `git.exit_code` |
| `HTTP <method> <route>` | `http.request.method`, `http.route`, `http.response.status_code` |

Spans never carry git arguments or output. An HTTP span is named after the
route template (`/{repo}/-/tree/{rev}/{path}`), never the path requested.

## Logs

JSON on stderr, one object per line (`log/slog`), at `GHM_LOG_LEVEL` and
above. A record logged inside a span has `trace_id`; records about one
repository have `repo_id`. Each git child is logged at `debug` with its
subcommand, outcome, exit code and duration, never its arguments.

Each request on the public port is logged at `info` as `http request` with
`method`, `route` (the template), `status`, `duration_ms`, `bytes` and
`subject` (the signed-in user's OIDC subject, empty when anonymous). Refused
authentication is logged at `warn` with its kind and the client address.
Paths, query strings, cookies, credentials and authorization codes are never
logged.
