# 9. CLI

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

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
  (and, with `GHM_LFS`, below `lfs_min_free`) included, and so is an installation
  that lacks a permission `GHM_ARCHIVE_*` needs. With a client key it
  prints the public half as a JSON Web Key, to register at the provider, and
  checks that the provider supports strict mode. It takes no lock, opens the
  state DB read-only and may run next to `serve`.
- `refs-at` and `export` take `<repo>` as the web interface does, or as
  `~<id>` alone. They need only `GHM_DATA_DIR`, take no lock, may run next to
  `serve`, and never change the state DB or a repository; git's `HOME` and
  `TMPDIR` are a scratch directory elsewhere. On a data directory they cannot
  write to (a read-only mount of a backup) they create nothing, whichever of
  `state.db-wal`/`-shm` the backup holds: when the log cannot be read in place
  (a `-wal` without its `-shm`) the state DB and its log are copied to a
  private directory under the system's temporary directory, read there, and
  removed. On a writable one SQLite may create its transient
  `state.db-wal`/`-shm` files, which stay until the next writer opens the
  DB, and nothing else. Without a state DB (section 6) a repository is named
  by ID, `~<id>` or `owner/name~<id>`; a name alone is an error saying so. A
  time before the first snapshot, including any before 1970, is an error.
  `refs-at` prints the snapshot's `refs` file (section 4) and names the snapshot on
  stderr, also for an expired one, which `export` refuses, as it does a terminal.
- `app-manifest [--org <name>] [--name <app>] [--out <dir>] [--public]
  [--issues] [--pulls] [--listen <addr>] [--allow-non-loopback] [--callback-url <url>]
  [--github-url <url>] [--github-api-url <url>]` serves, on a loopback
  address, a page whose single button posts the App manifest to GitHub: an
  App with `contents: read` and `metadata: read`, no events, an inactive
  webhook; `--issues` adds `issues: read` and `--pulls` `pull_requests: read`. The App is private, installable only on the account that owns it,
  unless `--public` is given; anyone can install a public App, so the next
  steps the command prints then include `GHM_INCLUDE`.
  A `--listen` address that is not loopback (for a published container port)
  is refused without both `--allow-non-loopback` and `--callback-url`.
  `--callback-url` is where the browser reaches the listener: always
  `http://`, a loopback address or `localhost`, and a port, because GitHub's
  redirect carries the code there unencrypted. The printed URL and the redirect
  use it, the command also prints where it listens, and a request with any
  other `Host` is refused (`421`). The page's path contains a random token only the terminal
  shows (`/` is `404`). GitHub's redirect is accepted only as a `GET` with
  this run's state; its code is exchanged once for the App's ID and key,
  written to `<out>/ghmirror-app-id` and `<out>/ghmirror-app.private-key.pem`
  (mode 0600). Existing files are never overwritten: the command fails before
  serving anything, and the write refuses a file that appeared since. It gives up after one hour.
