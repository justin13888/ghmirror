# 5. Retention and storage

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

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
  the window are removed by the same daily pass; the state row becomes
  `expired`. An expired repository that is listed and allowed again is mirrored
  from scratch.
- LFS objects (with `GHM_LFS`) go last in that pass: one that no live or
  archived history of any mirrored repository references any more is removed.
  Every repository on disk is searched first, orphans included; when one
  cannot be, nothing is removed. Nothing else removes an LFS object, and with
  `GHM_LFS` off they stay untouched.
- Issues, pull requests and releases (section 13): a version that was replaced,
  an item that was deleted upstream and an asset that is in no release any more
  are removed once that is longer ago than the window, whether or not
  `GHM_ARCHIVE_*` is still on.
- After the pass every repository is looked at, and measured again if its refs,
  its LFS objects or its size on disk have changed (section 6); the figures of a
  removed one go with it, and the sums and metrics are brought up to date. A snapshot is freed by the first pass after its
  refs have been archived for the whole window.
- Retention deletes by age, so it runs only when a complete discovery
  succeeded on the current clock within the last 15 minutes (or two poll
  intervals, if that is longer): GitHub accepting the App JWT bounds the
  clock's error to minutes. Otherwise the pass is postponed; a clock that
  jumped ahead while GitHub was unreachable deletes nothing.
- Disk guard: `min_free` (default `10%`, or a size such as `5GiB`). While free
  space on the data volume is below it, fetching and maintenance pause, serving
  continues, and the retention pass still runs: at once when the guard trips,
  then daily as usual. It resumes without a restart. Fetches already running
  when the guard trips are not interrupted; discovery continues. When the
  volume cannot be measured the last answer stands, and if it could never be
  measured the guard is tripped (reason `disk_unknown`) until it can.
- The volume of the LFS objects has a guard of its own, `lfs_min_free` (default:
  the value of `min_free`), whether or not it is the data volume. An object is
  fetched only if the volume stays above the threshold with it. This guard
  pauses LFS fetches and nothing else.
