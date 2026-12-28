# ghmirror specification

The contract the code is built and reviewed against. If code and this file
disagree, one of them is a bug; fix it in the same change.

The specification is split by topic. Sections keep their numbers; "section N"
anywhere in the code or in these files is the file with that number.

| Section | File |
|---|---|
| 2. Data layout | [spec/02-data-layout.md](spec/02-data-layout.md) |
| 3. Sync | [spec/03-sync.md](spec/03-sync.md) |
| 4. Snapshot history | [spec/04-history.md](spec/04-history.md) |
| 5. Retention and storage | [spec/05-retention.md](spec/05-retention.md) |
| 6. State DB | [spec/06-state.md](spec/06-state.md) |
| 7. HTTP interface | [spec/07-http.md](spec/07-http.md) |
| 8. Ops interface | [spec/08-ops.md](spec/08-ops.md) |
| 9. CLI | [spec/09-cli.md](spec/09-cli.md) |
| 10. Configuration | [spec/10-config.md](spec/10-config.md) |
| 12. Acceptance criteria | [spec/12-acceptance.md](spec/12-acceptance.md) |
| 13. Issues, pull requests and releases | [spec/13-archive.md](spec/13-archive.md) |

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

Git LFS objects are mirrored too when that is turned on (`GHM_LFS`); they are
files next to the repositories, or on a volume of their own. Issues, pull
requests and releases are archived next to them, each when turned on (section
13).

Non-goals (v1): wikis, non-GitHub hosts, an API like GitHub's, write access, multiple active replicas, SSH.

## 11. Packages

| Package | Owns |
|---|---|
| `cmd/ghmirror` | `main`, nothing else |
| `internal/config` | Loading and validating configuration |
| `internal/obs` | Logger, metric registry, tracer setup, ops server |
| `internal/clock` | The injected clock and its test double |
| `internal/datadir` | Data directory layout, session key, single-writer lock |
| `internal/state` | SQLite store and migrations, storage totals and daily samples |
| `internal/gitx` | Running git: environment, askpass, process groups, caps |
| `internal/mirror` | One repository: init, sync apply, snapshot log, read queries, measuring what it holds, maintenance, recovery |
| `internal/github` | App JWT, token cache, installation and repository listing, issues, pull requests and releases, rate limits |
| `internal/sched` | Discovery, filters, worker pool, backoff, orphaning, when storage is measured |
| `internal/lfs` | Git LFS objects: finding pointers, fetching, storage, removal, lookup for readers |
| `internal/archive` | Issues, pull requests and releases: reading them, documents and assets on disk, removal |
| `internal/retention` | Disk guard and the retention pass |
| `internal/auth` | OIDC, sessions, clone credentials |
| `internal/web` | HTML handlers, templates and charts |
| `internal/githttp` | Smart HTTP upload-pack and the download half of the Git LFS API |
| `internal/server` | The public handler: routing between auth, web and githttp, request logging, spans and metrics, listener settings |
| `internal/cli` | Subcommands and `serve` wiring |
| `internal/testing/*` | Fakes: GitHub API, upstream git over HTTP, OIDC provider, App manifest flow; a mirrored-repository fixture |
