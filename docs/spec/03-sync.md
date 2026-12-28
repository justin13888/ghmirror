# 3. Sync

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

Discovery, every cycle: list installations (`GET /app/installations`), then
each installation's repositories (`GET /installation/repositories`, 100 per
page). Pages are followed while the `Link` header names a next one; a short
page never ends a listing. A listing counts only if every page returned 200
and the number of distinct IDs collected equals what GitHub says there is:
`installations_count` of `GET /app` for installations; `total_count`, the same
on every page, for repositories.

What a complete listing shows is applied installation by installation: new
repositories, renames, transfers, reappearances. One installation whose listing
fails does not keep the others' repositories from being mirrored. What a
listing does not show counts only when the installations listing and every
installation's repository listing were complete: a repository absent from one
may have moved to the installation whose listing failed. A failed installations
listing changes nothing. Any failed listing makes the discovery incomplete,
which is reported (log, metric, status page) and is not a pause.

- Repositories are tracked by GitHub repo ID. A rename or transfer updates the
  name; the old name keeps resolving while no other repository holds it.
- Filters: `include` / `exclude` globs on lower-cased `owner/repo`
  (`path.Match` semantics; exclude wins), plus `skip_archived`, `skip_forks`.
  A filtered repository is `skipped` and never cloned. One that was cloned
  earlier keeps its data and is treated like an orphan for retention.
- A repository absent from 3 consecutive complete listings becomes `orphaned`
  (data kept, still served). An installation with `suspended_at` set makes its
  repositories `suspended`: they are not listed (no token is requested for a
  suspended installation), which counts neither as present nor as missing.
  Reappearing in a complete listing resets the count and makes an orphaned,
  suspended, skipped or expired repository `pending` again. Git errors never
  cause orphaning.
- A repository keeps being fetched until it is actually `orphaned`; being
  absent from one or two listings does not stop its syncs.
- A directory `repos/<id>.git` with no state row that no listing names (after
  the state DB was lost) gets a row under the placeholder name
  `-unlisted-/<id>` and is counted as missing like any other; it is never
  fetched and never deleted outside retention. While any installation is
  suspended such a directory is held instead, not counted: it may belong to
  the installation that cannot be listed.

A cycle starts every `poll_interval` (default 2m): discovery, then every due
repository (one whose next attempt has come, or lies further ahead than any
backoff can reach, which only a clock set back explains) is handed to the `workers` (default 4) goroutines. A cycle does not
wait for the previous one: a repository still queued or syncing is not queued
again, and a slow or hanging one occupies one worker and delays nobody else. A
cycle is complete when discovery was complete, nothing was paused and every
repository it dispatched has finished; failed repositories do not make it
incomplete. Per repository, holding that repository's mutex:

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

Failure handling: per-repository exponential backoff with jitter, capped at 1h
(`poll_interval` doubled per consecutive failure, the actual delay drawn from
the upper half of that); one failing repository never blocks another. Failing
to obtain an installation token is the API's failure, not the repository's: the
repository is skipped and keeps its status, and a first sync creates no
directory before it has a token.

Rate limits: a 429 is always one. A 403 is one only when GitHub says so:
`retry-after`, `x-ratelimit-remaining: 0`, or a message naming a rate limit or
abuse detection. Any other 403 (a missing permission, a suspended
installation) is an ordinary error of that request and pauses nothing. On a
rate limit honour `retry-after`, else wait for `x-ratelimit-reset` when
remaining is 0, else back off from 1 minute, doubling per endpoint until that
endpoint succeeds again; no pause is longer than 1h. A primary limit (remaining
0, no `retry-after`, not named secondary or abuse) pauses only the credential
that used its quota up: one installation's token, or the App JWT. Every other
limit is global: until it ends no API request is sent and no repository is
fetched.

Credentials: the App JWT is RS256, `iat` 60s in the past, `exp` 9 minutes
ahead. Installation tokens are cached and refreshed 10 minutes before expiry; a
401 from git or the API forces one refresh and one retry (from git that is
either a refused credential or a 401 in the middle of a command, when the token
died after the ref advertisement). The token reaches git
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

LFS objects (only with `GHM_LFS`): after each successful sync of a repository,
apart from the cycle and its workers, so that a large object delays no git
sync:

1. Find what its live and archived history references: every file under 1024
   bytes that is a Git LFS pointer. Only history that is new since the last
   search is read; all of it is after archived history expired (section 5).
2. Fetch what is not stored, the smallest first: the batch API of the remote
   (`<url>/info/lfs/objects/batch`, `basic` transfers, 100 objects and about
   4 GiB at a time), then 4 downloads at once. An object already stored for
   another repository is not fetched again.
3. An object larger than `lfs_max_object`, one that would take the total over
   `lfs_max_total`, and one that would take the volume below `lfs_min_free`
   wait, with that reason, and are looked at again after each sync. Nothing
   stored is evicted to make room.

An object that is not delivered, or is not what its pointer says, is asked for
again with a growing delay (up to 1h) and does not stop the others. When the
batch API itself fails, the same goes for the whole repository. Neither is a
failure of the repository's sync: its git history is mirrored and served. The
installation token goes to the batch API of the remote and nowhere else: a
redirect of that request is an error, a download gets only the headers the
answer names for it, and an `https` remote only gets `https` downloads. A
download without a byte for 2 minutes is given up.

Issues, pull requests and releases (only with `GHM_ARCHIVE_*`) are read after a
successful sync too, apart from the cycle and its workers: section 13.

Maintenance (after syncs that changed a repository, at most daily per
repository) uses only non-deleting commands: `git repack -d --geometric=2
--write-midx`, `git commit-graph write --reachable --split`,
`git pack-refs --all`. The time of the last run is kept in memory, so a restart
may cost each repository one extra run.
