# 10. Configuration

Part of the [ghmirror specification](../spec.md); "section N" refers to the
file of that number in this directory.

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
| `GHM_OIDC_CLIENT_SECRET_FILE` | exactly one of these two | |
| `GHM_OIDC_CLIENT_KEY_FILE` | exactly one of these two | |
| `GHM_OIDC_MACHINE_AUDIENCE` | no | unset: machine tokens are refused |
| `GHM_DATA_DIR` | no | `/data` |
| `GHM_INCLUDE` / `GHM_EXCLUDE` | no | `*/*` / empty (comma-separated globs) |
| `GHM_SKIP_ARCHIVED` / `GHM_SKIP_FORKS` | no | `false` |
| `GHM_POLL_INTERVAL` | no | `2m` |
| `GHM_WORKERS` | no | `4` |
| `GHM_RETENTION` | no | `365d` |
| `GHM_MIN_FREE` | no | `10%` |
| `GHM_LFS` | no | `false` |
| `GHM_LFS_DIR` | no | unset: `lfs` in `GHM_DATA_DIR` |
| `GHM_LFS_MAX_OBJECT` / `GHM_LFS_MAX_TOTAL` | no | unset: no limit |
| `GHM_LFS_MIN_FREE` | no | unset: as `GHM_MIN_FREE` |
| `GHM_ARCHIVE_ISSUES` / `GHM_ARCHIVE_PULLS` / `GHM_ARCHIVE_RELEASES` | no | `false` |
| `GHM_HTTP_ADDR` / `GHM_OPS_ADDR` | no | `:8080` / `:9090` |
| `GHM_HEALTHCHECK_PING_URL` | no | unset |
| `GHM_LOG_LEVEL` | no | `info` |
| `GHM_GITHUB_URL` / `GHM_GITHUB_API_URL` | no | `https://github.com` / `https://api.github.com` |

`GHM_OIDC_CLIENT_KEY_FILE` names an Ed25519 private key in PKCS #8 PEM and
turns strict mode on (section 7). Setting both files, or neither, is an error.
`GHM_OIDC_MACHINE_AUDIENCE` is one audience, compared exactly; access tokens
the issuer made for it work as a git password (section 7).

Value formats: durations are Go durations with an optional leading day count
(`90s`, `2m`, `365d`, `1d12h`); `GHM_RETENTION` also accepts `forever`;
`GHM_MIN_FREE` is a percentage (`10%`) or a size (`5GiB`, `500MB`), `0`
disabling the guard, and `GHM_LFS_MIN_FREE` likewise; the two LFS limits are
sizes, `0` being no limit; `GHM_LFS_DIR` is an absolute path, not the data
directory itself nor inside its `repos`, `archive` or `.ghmirror`; globs are lower-cased and must have the form
`owner/repo`; in YAML the two glob settings, and only those, may be lists. Every problem is
reported at once, naming the variable. Port `0` in a listen address lets the
operating system choose; the bound address is logged. `refs-at`, `export` and
`app-manifest` read only `GHM_DATA_DIR`, `GHM_LOG_LEVEL` and the two GitHub
URLs: nothing else is required or validated, but unknown names are errors.
