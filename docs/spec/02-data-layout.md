# 2. Data layout

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

```
<data>/
  .ghmirror/
    state.db        SQLite (WAL); operational state only
    lock            exclusive flock held by the single writer
    session.key     32 random bytes; HMAC key for sessions and clone credentials
    tmp/            TMPDIR for git and bundle files
    home/           HOME for git children (empty)
  repos/<github-repo-id>.git   bare repositories
  lfs/                         only with GHM_LFS; GHM_LFS_DIR puts it elsewhere
    objects/ab/cd/<oid>        Git LFS objects, <oid> (SHA-256) starting with abcd
    tmp/                       objects being received
  archive/<github-repo-id>/    issues, pull requests and releases (section 13)
```

An LFS object is stored once, however many repositories reference it. It is
received in `tmp/`, checked against its size and SHA-256, synced, and renamed
into place, so whatever is under `objects/` is whole. `<oid>` is 64 lower-case
hex digits wherever it becomes a path. An LFS directory belongs to one data
directory: its unreferenced objects are removed (section 5). At startup the
`ghmirror-object-*` files an interrupted download left in its `tmp/` are
removed; any other file there, and any under `objects/` that is not named like
an object, is left alone.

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
