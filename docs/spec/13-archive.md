# 13. Issues, pull requests and releases

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

Each of the three kinds is off by default and turned on by itself:
`GHM_ARCHIVE_ISSUES`, `GHM_ARCHIVE_PULLS`, `GHM_ARCHIVE_RELEASES`. The first two
need the App permission of the same name (read-only), which `ghmirror check`
verifies on every installation; releases need only the contents. A kind that is
turned off is not read any more; what is stored of it stays readable, and
expires as below.

What is kept:

- Issues and pull requests: title, text, state and its reason, author, labels,
  assignees, milestone, lock, times, and every comment. For a pull request also
  draft and merge state, both ends, reviews, and comments on the diff with the
  lines they are on.
- Releases: tag, name, text, author, times, and the content of every asset.
- Not kept: the timeline of events, a pull request's own diff and commits
  (unless a mirrored ref reaches them), draft releases, reactions, and the
  images and files that a text links to.

## Files

```
<data>/archive/<github-repo-id>/
  issue/<number>/<version>.json
  pull/<number>/<version>.json
  release/<release-id>/<version>.json
  assets/<asset-id>
```

A document is JSON with `"format": 1`, the kind, the repository's ID, when it was
fetched, and the thread or the release (`internal/archive`, type `Document`). It
holds what a person wrote or decided and not upstream's counters, so two
fetches differ only when something did. A changed item gets the next version; one
whose content is the same but for the time of its last change does not. Versions
and assets are written to `.ghmirror/tmp`, synced and renamed into place, before
the state DB knows of them. Paths are made from numbers alone. An asset is
checked against the size, and the SHA-256 where upstream gives one.

The index is in the state DB (section 6). Without it, the first read of a
repository rebuilds it from the files.

## Reading

After a successful sync of a repository, apart from the cycle and its workers, a
kind is read when an hour has passed since it last was. No failure here is one
of the repository's sync.

1. Issues and pull requests are listed by last change, back to an hour before
   the last successful read, and so are all comments: an edited comment does not
   move its issue. What has changed is fetched whole. A listing that is not there
   because the repository has turned issues or pull requests off is no failure:
   for a `404` of the pull requests the repository itself is asked, and unless it
   says so under the same ID, the `404` is an error.
2. Once a day the listings are read to their end. An item that is missing, or has
   another number of comments than stored, is asked for by itself; `404`, `410`
   or a move to another repository means that it is deleted, once the repository
   itself has been asked for: if it has another name by now, cannot be read or
   has turned issues or pull requests off, the read ends and deletes nothing.
   The absence from a listing alone never means that.
3. Releases are listed whole each time, and assets not stored yet are
   downloaded. A download without a byte for 2 minutes is given up.

An edit of a review's text is seen when its pull request next changes: upstream
has no listing of those.

An item that cannot be fetched does not stop the others; ten of them end the
read. A read with a failure is repeated from where the last successful one
was, an hour later, and its error is on the pages. Below `min_free` nothing
is stored, and an asset is only fetched if the volume stays above it. While less
than a fifth of an installation's API quota is left, reading waits, so that
discovery never does; the next cycle goes on, and what is stored is not
fetched again.

The installation token goes to the API and nowhere else: an asset's download
redirects to a storage host, which gets a request without it, over `https` if
the API is. The signed URL is in no log line or error. A refusal of the storage
host, whatever its status, is an error of that asset and pauses nothing.

## Retention

A version is kept for `retention` after another replaced it, an item and all its
versions for as long after it was found deleted, and an asset after it was found
in no release. The pass of section 5 removes them, on the same condition of a
trusted clock. The archive of a repository goes with its mirror.

## Pages

Behind sign-in like every page (section 7), read-only and without scripts. A
repository has them for the kinds that were read at least once.

- Lists have 50 rows a page, issues and pull requests by number and releases
  by date; `?state=` narrows to `open`, `closed` or `merged`.
- A thread shows its text and then comments, reviews and comments on the diff
  in order of time, 50 a page. `?version=N` shows an older version while it is
  kept. What upstream deleted is marked.
- Texts are rendered as READMEs are, but without relative links, which would lead
  nowhere. All of a page's texts together have 4 seconds and 4 MiB of output;
  what is over that is shown as it was written.
- An asset is always sent as an attachment of type `application/octet-stream`.
- There is no API compatible with GitHub's.
