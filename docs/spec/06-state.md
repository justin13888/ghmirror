# 6. State DB

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

Operational state only; deleting it loses no history. On an empty DB the next
discovery re-adopts existing `repos/<id>.git` directories.

- `repos`: id, installation_id, full_name, status (`pending`, `ok`, `failing`,
  `orphaned`, `suspended`, `skipped`, `expired`), private, archived, fork,
  missing_count, orphaned_at, last_sync_at, last_success_at, last_error,
  fail_count, next_attempt_at, size_bytes.
- `repo_names`: lower-cased name to repo ID, current and historical.
- `lfs_objects`: the LFS objects stored: oid, size, stored_at.
- `lfs_refs`: repo ID, oid and size of each LFS object a repository's history
  references, and whether only retained history does (`retained`); while it is not stored, why (`pending`, `too_large`, `budget`,
  `disk`, `error`), last_error, fail_count, next_attempt_at.
- `lfs_repos`: how far each repository's history has been searched for LFS
  pointers, and the last error, fail_count and next_attempt_at of its fetches.
- `archive_syncs`: for each repository and kind (`issue`, `pull`, `release`) when
  it was last tried, read and read to the end, and the last error.
- `archive_items`: the issues, pull requests and releases: title, state, author,
  times, numbers of comments, current version, when it was found deleted.
- `archive_versions`: each version kept of them: when it was fetched, when it was
  replaced, and its size.
- `archive_assets`: the assets of releases: name, size, when it was stored, when
  it was found gone, last_error.
- `repo_usage`: the last measurement of each repository: live, retained and
  other git bytes, when, and of which refs and objects; and the live and retained
  bytes of its issues, pull requests and releases, summed from the tables above.
- `repo_snapshots`: for each of its newest snapshots the git and LFS bytes it
  references, those it alone holds, and when it was archived.
- `usage_samples`: one row a day (UTC) for everything, each owner and each
  repository; kept for 400 days. Like history they are deleted by age only while
  the clock is trusted (section 5).
- `meta`: schema version and small key/values, among them the volumes and
  limits that the storage pages show.

Storage is measured in the background, never for a page: after a sync that
changed something, at most once an hour per repository, and after a retention
pass where the refs, the LFS objects or the size on disk are not the ones last
measured; one repository at a time. Live is what upstream's refs reach,
retained what only archived refs reach, both as the size of the objects in
their packs; other is the rest of the directory. What a snapshot alone holds
is what no other snapshot, archived ref or live ref reaches: the space freed
when it alone expires. The 500 newest snapshots are measured one by one, fewer
for a repository with very many refs; where more than 500 000 objects lie
between them, none is. A measurement that fails is logged and counted, and
keeps neither syncs nor other repositories from going on.

At startup `lfs_objects` is made to agree with the LFS directory: an object
whose file is gone is fetched again, and a file without a row gets one. The
`archive_*` tables of a repository are rebuilt from its files when it has none.

Migrations are embedded and applied at start. Only the process holding
`<data>/.ghmirror/lock` syncs, maintains or prunes; a second process serves
read-only: it opens the state DB file read-only (and refuses to start on a
schema version it does not expect) and its repository store rejects every
mutating operation. A writable repository store, and a writable state DB
handle, can only be built from the held lock, which they keep alive; one built
without it is read-only, and one whose lock has been released becomes read-only. `serve` waits up to 60
seconds at startup for the lock (a predecessor may still be shutting down)
before it settles for read-only mode. A read-only process reports
`ghmirror_writer 0`, tries the lock every 30 seconds, and exits non-zero once
it is free, to be restarted as the writer; it never promotes itself in place.
