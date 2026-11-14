# ghmirror specification

The contract the code is built and reviewed against. If code and this file
disagree, one of them is a bug; fix it in the same change.

## 1. Product

One Go binary that continuously mirrors every repository a GitHub App can read
(narrowed by globs), keeps history upstream has discarded for a retention
window, and serves the mirrors read-only over HTTP: a server-rendered HTML
browser and `git clone`. State is a SQLite file next to the repositories. It is
deployed as one container with one volume.

Principles:

- One binary, one container, one volume. No sidecars, no external database.
- Git is the storage format. History and snapshots are git objects and refs.
- Read-only by construction: no code path accepts a push or mutates a mirror on
  behalf of a reader.
- Zero-surprise defaults. Unknown configuration is an error.
- Docs fit in `README.md` plus `docs/observability.md`.

Non-goals (v1): issues, PRs, releases, wikis, LFS objects, non-GitHub hosts,
write access, multiple active replicas, SSH.

## 2. Data layout

```
<data>/
  .ghmirror/
    state.db        SQLite (WAL); operational state only
    lock            exclusive flock held by the single writer
    session.key     32 random bytes; HMAC key for sessions and clone credentials
    tmp/            TMPDIR for git and bundle files
    home/           HOME for git children (empty)
  repos/<github-repo-id>.git   bare repositories
```

A repository is created as `<id>.git.tmp` and renamed into place once
initialised. Repository directories are only ever resolved from a numeric ID
taken from the state DB, never from request input.

Ref namespaces inside a mirror:

| Namespace | Meaning |
|---|---|
| `refs/heads/*`, `refs/tags/*` | Live refs, equal to upstream after a sync |
| `refs/ghmirror/incoming/{heads,tags}/*` | Fetch staging; hidden from clients |
| `refs/ghmirror/archive/<unix-ts>/{heads,tags}/<name>` | A tip upstream overwrote or deleted |
| `refs/ghmirror/log` | Snapshot log (section 4) |

Config written at init: `core.logAllRefUpdates=false`, `gc.auto=0`,
`maintenance.auto=false`, `gc.pruneExpire=never`,
`core.fsync=committed,reference`, `fetch.unpackLimit=1`,
`uploadpack.hideRefs=refs/ghmirror/incoming`,
`uploadpack.allowReachableSHA1InWant=true`, `uploadpack.allowFilter=true`.
Reflogs are off on purpose: git deletes a ref's reflog with the ref, so they
protect nothing, and they would pin objects past retention.

## 3. Sync

Discovery, every cycle: list installations (`GET /app/installations`), then
each installation's repositories (`GET /installation/repositories`, 100 per
page). A listing counts only if every page returned 200 and the number of
collected IDs equals `total_count`; an incomplete listing changes nothing.

- Repositories are tracked by GitHub repo ID. A rename or transfer updates the
  name; the old name keeps resolving while no other repository holds it.
- Filters: `include` / `exclude` globs on lower-cased `owner/repo`
  (`path.Match` semantics; exclude wins), plus `skip_archived`, `skip_forks`.
  A filtered repository is `skipped` and never cloned. One that was cloned
  earlier keeps its data and is treated like an orphan for retention.
- A repository absent from 3 consecutive complete listings becomes `orphaned`
  (data kept, still served). An installation with `suspended_at` set makes its
  repositories `suspended`. Git errors never cause orphaning.

Per repository, every `poll_interval` (default 2m) on `workers` (default 4)
goroutines, holding that repository's mutex:

1. If the disk guard is tripped (section 5), skip. Otherwise, if the previous
   operation on this repository failed, first remove stale lock and temporary
   files (the startup sweep below): a failure may mean a git child was killed.
   Then run step 7, so that changes an earlier sync applied but did not log
   are recorded before the refs move again.
2. `git ls-remote --symref <url> HEAD 'refs/heads/*' 'refs/tags/*'`.
3. Compare with the repository's own live refs and HEAD (never with the state
   DB). Equal: record success and stop.
4. `git fetch --no-tags --prune --force --no-write-fetch-head` into
   `refs/ghmirror/incoming/{heads,tags}/*`. Never `--atomic`.
5. Plan = diff(live refs, staged refs). A head update is a fast-forward when
   the old tip is an ancestor of the new one; any tag change is non-ff.
6. Apply in four idempotent `git update-ref --no-deref --stdin -z`
   transactions, each with old-value checks: **(a)** create an archive ref for
   every non-ff or deleted tip, **(b)** delete live refs, **(c)** create/update
   live refs, **(d)** point HEAD at upstream's default branch. Deletes and
   creates are separate because git rejects replacing `a` with `a/b` in one
   transaction; HEAD is separate because git rejects a transaction that
   updates both HEAD and the branch HEAD points at. Archive timestamps are
   unique per repository (`max(now, last+1)`). An archive ref for the same
   name and tip that no snapshot names is left over from an interrupted apply:
   it is deleted in the same transaction that creates the new one, so a re-run
   after a crash does not duplicate, the tip is never without a ref, and
   retention counts from the moment the tip really stopped being live. An
   archive ref a snapshot names is history and is never replaced.
7. Append to the snapshot log if the live map differs from the log tip.
8. If the staged refs differ from the `ls-remote` result, the remote moved
   mid-sync: re-poll immediately, without backoff.

A kill at any point leaves every previously observed tip either live or
archived. At startup, after taking the lock and before any worker runs: remove
stale `*.lock` files, `objects/pack/tmp_*`, `objects/pack/*.keep` and other
temporary object files in every repository, remove leftover `*.git.tmp`
directories, finish an interrupted object reclaim (section 5), and run step 7
for every repository.

Failure handling: per-repository exponential backoff with jitter, capped at 1h;
one failing repository never blocks another. On 403/429 from the API honour
`retry-after`, else wait for `x-ratelimit-reset` when remaining is 0, else back
off from 1 minute; this pause is global.

Credentials: the App JWT is RS256, `iat` 60s in the past, `exp` 9 minutes
ahead. Installation tokens are cached and refreshed 10 minutes before expiry; a
401 from git or the API forces one refresh and one retry. The token reaches git
only through `GIT_ASKPASS` (the ghmirror binary re-executed with a marker
variable) and the child's environment. The helper answers a prompt only when
the URL in it has the scheme and host of the configured remote, and upstream
commands run with `http.followRedirects=false`, so a redirect to another host
gets no credential. It never appears in a URL, argv, git
config, a log line, a span attribute or an error string. Git children get an
allowlisted environment (no inherited `GIT_TRACE*`, `GIT_CURL_VERBOSE`), empty
system/global config, `GIT_TERMINAL_PROMPT=0`, and their own process group. On
cancellation or timeout the group gets SIGTERM, so git removes its lock files,
and SIGKILL if it is still there after a grace period. A command on a
repository runs with `GIT_DIR` set to it (and `safe.directory` for it), so git
never discovers another repository: a damaged mirror is an error, not a reason
to operate on an enclosing repository, and a volume owned by another UID is
not refused. Commands that talk to upstream run with
`GIT_ALLOW_PROTOCOL=http:https`; the remote URL must be a plain http(s) URL
without credentials. Git 2.46 or newer is required.

Maintenance (after syncs that changed a repository, at most daily per
repository) uses only non-deleting commands: `git repack -d --geometric=2
--write-midx`, `git commit-graph write --reachable --split`,
`git pack-refs --all`.

## 4. Snapshot history

`refs/ghmirror/log` is a linear commit chain. Each commit records one observed
change of the live ref map:

- Tree: one file `refs`. First line `HEAD <refname>` when HEAD is set, then
  `<sha> <refname>` lines sorted by refname, each ending in `\n`.
- Committer date: observation time, strictly greater than the parent's.
- Message: subject `snapshot`, a blank line, then one line per ref change:
  `<create|update|force|delete> <refname> <old-sha|-> <new-sha|-> [<archive-ref>]`.
  A change of HEAD alone has no line; the `refs` file records it.

The ref map at time T is the `refs` file of the newest log commit dated at or
before T; asking for a time before the first commit is an error. A snapshot
whose tips no longer all exist (retention) is listed and marked expired. The
log itself is never truncated.

Recovery paths, none of which write to a mirror: archive refs are fetchable by
name, any retained commit by SHA, and a bundle of the ref map at T can be
downloaded. The bundle is assembled by ghmirror (a v2 bundle header naming the
refs as they were at T, followed by the output of `git pack-objects --revs`),
because `git bundle create` can only name refs that exist in the repository.

## 5. Retention and storage

- Live upstream history is never pruned.
- `retention` (default `365d`; `forever` disables): daily, per repository under
  its mutex, delete archive refs whose timestamp is older than the window
  (strictly before `now - retention`; one archived exactly then is kept); if
  any were deleted, reclaim with `git repack -a -d` and
  `git prune --expire=now`, then rewrite the commit graph if there is one.
  This is the only code path that deletes objects. A marker file in the
  repository records a reclaim in progress, so one interrupted after the refs
  were deleted is finished at startup or by the next pass.
- Repositories `orphaned` (or skipped after having been cloned) for longer than
  the window are removed; the state row becomes `expired`.
- Disk guard: `min_free` (default `10%`, or a size such as `5GiB`). While free
  space on the data volume is below it, fetching and maintenance pause, serving
  continues, and the retention pass still runs. It resumes without a restart.

## 6. State DB

Operational state only; deleting it loses no history. On an empty DB the next
discovery re-adopts existing `repos/<id>.git` directories.

- `repos`: id, installation_id, full_name, status (`pending`, `ok`, `failing`,
  `orphaned`, `suspended`, `skipped`, `expired`), private, archived, fork,
  missing_count, orphaned_at, last_sync_at, last_success_at, last_error,
  fail_count, next_attempt_at, size_bytes.
- `repo_names`: lower-cased name to repo ID, current and historical.
- `meta`: schema version and small key/values.

Migrations are embedded and applied at start. Only the process holding
`<data>/.ghmirror/lock` syncs, maintains or prunes; a second process serves
read-only: it opens the state DB file read-only (and refuses to start on a
schema version it does not expect) and its repository store rejects every
mutating operation. A writable repository store can only be built from the
held lock, which it keeps alive; a store built without one is read-only, and
one whose lock has been released becomes read-only. `serve` waits up to 60
seconds at startup for the lock (a predecessor may still be shutting down)
before it settles for read-only mode. A read-only process reports
`ghmirror_writer 0`, tries the lock every 30 seconds, and exits non-zero once
it is free, to be restarted as the writer; it never promotes itself in place.

## 7. HTTP interface (public port, default `:8080`)

Every route except `/auth/*` and `/static/*` requires authentication. All HTML
is rendered server-side with `html/template`; there is no JavaScript.
Responses carry `Content-Security-Policy: default-src 'none'; style-src 'self';
img-src 'self'; form-action 'self'; frame-ancestors 'none'`,
`X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin`.

Authentication:

- Browser: OIDC authorization code flow with PKCE against `oidc_issuer`
  (`/auth/login`, `/auth/callback`, `POST /auth/logout`). State, nonce and the
  PKCE verifier live in a short-lived signed cookie. The session is a signed
  cookie (`__Host-` prefixed, `Secure`, `HttpOnly`, `SameSite=Lax`, 12h)
  holding subject, display name and expiry. Any user the issuer signs in has
  the same read-only access; there are no roles.
- Git: HTTP Basic, any username, password = a clone credential minted at
  `/auth/credential` by a signed-in user: `ghm_<payload>.<mac>`, HMAC-SHA256
  with `session.key`, valid 24h, stateless. Missing or bad credentials get
  `401` with `WWW-Authenticate: Basic realm="ghmirror"`.
- The service refuses to start without OIDC configuration. Authentication
  failures are rate-limited and counted.

Routes (`{repo}` is `owner/name`, or `owner/name~<id>` to address a repository
shadowed by another holding the same name; active repositories win a name):

| Route | Content |
|---|---|
| `/` | Repository list: search (`?q=`), status, last sync, last error, size |
| `/-/status` | Sync health: last cycle, paused state, failing repositories |
| `/{repo}` | Summary: README (markdown rendered, raw HTML disabled), clone URL |
| `/{repo}/-/tree/{rev}/{path}` | Directory listing |
| `/{repo}/-/blob/{rev}/{path}` | File with syntax highlighting (size-capped) |
| `/{repo}/-/raw/{rev}/{path}` | File bytes, `text/plain` or attachment |
| `/{repo}/-/commits/{rev}` | Paged commit log |
| `/{repo}/-/commit/{sha}` | Commit with diff (size-capped) |
| `/{repo}/-/refs` | Branches and tags |
| `/{repo}/-/history` | Snapshot timeline with change lines and archive refs |
| `/{repo}/-/snapshot/{unix-ts}` | Ref map at a snapshot, linking into tree/commits |
| `/{repo}/-/bundle?at={RFC3339}` | Bundle download of the ref map at that time |
| `/{repo}.git/info/refs?service=git-upload-pack` | Smart HTTP advertisement |
| `/{repo}.git/git-upload-pack` | Smart HTTP upload-pack (`Git-Protocol` forwarded) |

`{rev}` is a 40-hex SHA or the longest ref name matching the path prefix. Any
other git service, including `git-receive-pack`, gets `403` with a fixed body.
Git is invoked as a subprocess with arguments after `--end-of-options`, never
through a shell, with a timeout and an output cap; upload-pack concurrency is
bounded.

## 8. Ops interface (internal port, default `:9090`, unauthenticated)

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
after each completed cycle.

## 9. CLI

`ghmirror serve` (default), `check` (validate config, App auth, OIDC discovery
and data dir; print what would be mirrored and skipped), `refs-at <repo>
<RFC3339>`, `export <repo> --at <RFC3339>` (bundle to stdout), `app-manifest`
(create the GitHub App through a localhost callback; writes the App ID and
key), `version`, `help [command]`. Exit codes: `0` success, `1` failure, `2`
usage error. Errors are one line on stderr, output on stdout, logs JSON on stderr.

- `serve` opens the ops port, takes the writer lock (section 6), opens the
  state DB, runs startup recovery (writer only), then starts the scheduler
  and retention (writer only) and the public server. On SIGINT or SIGTERM it
  stops them in reverse order within 20 seconds, flushes traces (2 seconds at
  most; a failure is a logged warning only), closes the state DB and releases
  the lock. A signal during startup abandons the startup cleanly; a second
  signal kills the process at once. A service that stops by itself stops the
  others and the exit code is `1`. If a service does not stop in time the
  exit code is `1` and the lock is kept until the process is gone: nothing
  else may become the writer while this process might still be writing.
- `check` prints one line per check (`ok`, `FAIL`, or `skip` when a
  prerequisite failed) and exits `1` if any failed, free space below `min_free`
  included. It takes no lock, opens the state DB read-only and may run next to `serve`.
- `refs-at` and `export` take `<repo>` as the web interface does. They need
  only `GHM_DATA_DIR`, take no lock, may run next to `serve`, and never
  change the state DB or a repository; git's `HOME` and `TMPDIR` are a
  scratch directory elsewhere. On a data directory they cannot write to (a
  read-only mount of a backup) they create nothing; on a writable one SQLite
  may create its transient `state.db-wal`/`-shm` files, and nothing else. A
  time before the first snapshot, including any before 1970, is an error.
  `refs-at` prints the snapshot's `refs` file (section 4) and names the snapshot on
  stderr, also for an expired one, which `export` refuses, as it does a terminal.
- `app-manifest [--org <name>] [--name <app>] [--out <dir>] [--listen <addr>]
  [--github-url <url>] [--github-api-url <url>]` serves, on a loopback
  address, a page whose single button posts the App manifest to GitHub: a
  private App with `contents: read` and `metadata: read`, no events, an
  inactive webhook. The page's path contains a random token only the terminal
  shows (`/` is `404`). GitHub's redirect is accepted only as a `GET` with
  this run's state; its code is exchanged once for the App's ID and key,
  written to `<out>/ghmirror-app-id` and `<out>/ghmirror-app.private-key.pem`
  (mode 0600). Existing files are never overwritten: the command fails before
  serving anything, and the write refuses a file that appeared since. It gives up after one hour.

## 10. Configuration

Environment variables first; an optional YAML file (`GHM_CONFIG`) has the same
keys in lower case without the prefix. Unknown YAML keys and unknown `GHM_*`
variables are errors.

| Variable | Required | Default |
|---|---|---|
| `GHM_APP_ID` | yes | |
| `GHM_APP_KEY_FILE` | yes | |
| `GHM_PUBLIC_URL` | yes | |
| `GHM_OIDC_ISSUER` | yes | |
| `GHM_OIDC_CLIENT_ID` | yes | |
| `GHM_OIDC_CLIENT_SECRET_FILE` | no | unset (PKCE public client) |
| `GHM_DATA_DIR` | no | `/data` |
| `GHM_INCLUDE` / `GHM_EXCLUDE` | no | `*/*` / empty (comma-separated globs) |
| `GHM_SKIP_ARCHIVED` / `GHM_SKIP_FORKS` | no | `false` |
| `GHM_POLL_INTERVAL` | no | `2m` |
| `GHM_WORKERS` | no | `4` |
| `GHM_RETENTION` | no | `365d` |
| `GHM_MIN_FREE` | no | `10%` |
| `GHM_HTTP_ADDR` / `GHM_OPS_ADDR` | no | `:8080` / `:9090` |
| `GHM_HEALTHCHECK_PING_URL` | no | unset |
| `GHM_LOG_LEVEL` | no | `info` |
| `GHM_GITHUB_URL` / `GHM_GITHUB_API_URL` | no | `https://github.com` / `https://api.github.com` |

Value formats: durations are Go durations with an optional leading day count
(`90s`, `2m`, `365d`, `1d12h`); `GHM_RETENTION` also accepts `forever`;
`GHM_MIN_FREE` is a percentage (`10%`) or a size (`5GiB`, `500MB`), `0`
disabling the guard; globs are lower-cased and must have the form
`owner/repo`; in YAML the two glob settings, and only those, may be lists. Every problem is
reported at once, naming the variable. Port `0` in a listen address lets the
operating system choose; the bound address is logged. `refs-at`, `export` and
`app-manifest` read only `GHM_DATA_DIR`, `GHM_LOG_LEVEL` and the two GitHub
URLs: nothing else is required or validated, but unknown names are errors.

## 11. Packages

| Package | Owns |
|---|---|
| `cmd/ghmirror` | `main`, nothing else |
| `internal/config` | Loading and validating configuration |
| `internal/obs` | Logger, metric registry, tracer setup, ops server |
| `internal/clock` | The injected clock and its test double |
| `internal/datadir` | Data directory layout, session key, single-writer lock |
| `internal/state` | SQLite store and migrations |
| `internal/gitx` | Running git: environment, askpass, process groups, caps |
| `internal/mirror` | One repository: init, sync apply, snapshot log, read queries, maintenance, recovery |
| `internal/github` | App JWT, token cache, installation and repository listing, rate limits |
| `internal/sched` | Discovery, filters, worker pool, backoff, orphaning |
| `internal/retention` | Disk guard and the retention pass |
| `internal/auth` | OIDC, sessions, clone credentials |
| `internal/web` | HTML handlers and templates |
| `internal/githttp` | Smart HTTP upload-pack |
| `internal/cli` | Subcommands and `serve` wiring |
| `internal/testing/*` | Fakes: GitHub API, upstream git over HTTP, OIDC provider, App manifest flow |

## 12. Acceptance criteria

Each has a test named `TestAcceptance_<ID>`; `mise run acceptance:check`
verifies the mapping.

| ID | Criterion |
|---|---|
| ReadOnly | A push and every non-upload-pack service are refused; no receive-pack code path exists |
| FilterNeverClones | A repository excluded by a glob, or not granted to the App, is never cloned |
| ForcePushArchived | After an upstream force-push the old tip is under `refs/ghmirror/archive/` and fetchable |
| DeletionArchived | After an upstream branch deletion the old tip is archived and fetchable |
| RefsAt | The ref map at an arbitrary past timestamp is exact |
| MaintenanceKeepsTips | Maintenance never removes an object that was a tip inside the retention window |
| RetentionPrunes | Past the window, superseded tips are gone, space is reclaimed, live history is identical |
| DiskGuard | Below `min_free` fetching pauses and serving continues; it resumes when space returns |
| TokenExpiry | Token expiry mid-run causes no failed sync |
| TokenNeverLeaks | The installation token appears in no log line, repository file or process argv |
| KillMidSync | A kill at each apply step and mid-fetch leaves repositories consistent; the next cycle recovers |
| SingleWriter | A second process cannot sync, maintain or prune |
| StateLoss | Deleting the state DB loses no repository and no history |
| ApiFailureNoOrphan | A failed or partial listing orphans nothing |
| AuthRequired | Without a session or clone credential nothing is readable |
| ReadmeOnly | A new user reaches a working mirror using only the README (against the fakes) |
