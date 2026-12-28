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
  references; while it is not stored, why (`pending`, `too_large`, `budget`,
  `disk`, `error`), last_error, fail_count, next_attempt_at.
- `lfs_repos`: how far each repository's history has been searched for LFS
  pointers, and the last error, fail_count and next_attempt_at of its fetches.
- `meta`: schema version and small key/values.

At startup `lfs_objects` is made to agree with the LFS directory: an object
whose file is gone is fetched again, and a file without a row gets one.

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
