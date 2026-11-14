# 4. Snapshot history

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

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
