# 8. Ops interface (internal port, default `:9090`, unauthenticated)

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

- `/healthz`: process is up. `serve` opens the ops port first, so this
  answers while the writer lock is awaited and startup recovery runs.
- `/readyz`: `200` when every named readiness check passes, else `503`, with
  a JSON body listing each check and its result: `startup` (every service has
  started), `state_db` (the state DB answers), `public_listener` (the public
  listener is accepting). A check has 5 seconds and is never evaluated twice
  at once. Sync freshness is deliberately not part of readiness.
- `/metrics`: Prometheus, with the Go runtime and process collectors. Every
  `ghmirror_*` metric is listed in `docs/observability.md`; a test fails if
  the two differ.
- Any other path is `404`; only `GET` and `HEAD` are allowed.

Traces: OpenTelemetry over OTLP/HTTP, enabled when
`OTEL_EXPORTER_OTLP_ENDPOINT` is set. Spans: sync cycle, repository sync, each git command, each GitHub API
call, each HTTP request. Logs are JSON (`log/slog`) with `trace_id`, `repo_id`
and `cycle_id` where they apply. `healthcheck_ping_url`, if set, is requested
after each completed cycle (section 3: not after a paused cycle or one whose
discovery was incomplete); a failed ping is logged and nothing more.
