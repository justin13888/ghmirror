# ghmirror

Read-only GitHub mirror: one Go binary that mirrors every repository a GitHub
App can read, keeps superseded history for a retention window, and serves the
mirrors over HTTP (HTML browser and `git clone`). `docs/spec.md` and `docs/spec/` are the
contract; read it before changing behaviour, and change it in the same commit
when behaviour changes.

## Layout

- `cmd/ghmirror`: `main` only.
- `internal/<pkg>`: one responsibility each; the table in `docs/spec.md`
  section 11 says which package owns what.
- `internal/testing/*`: fakes for the GitHub API, upstream git and OIDC.
- `charts/ghmirror`: the Helm chart. `test/e2e`: binary and cluster end-to-end.
- `mise.toml`: every check and tool version. Add a check there, never as a raw
  command in `hk.pkl` or a workflow.
- `vibe-check.toml`: how CI covers those checks: vibe-check's own command line
  for some tools, the mise task for the rest. `check`'s list and this file must
  agree; `test/acceptance/ci_parity_test.go` enforces it.

## Quality

```bash
mise run check   # the whole gate; CI covers all of it through vibe-check
mise run test    # unit and package tests only, race detector on
mise run e2e     # the real binary against the fakes (build tag `e2e`; part of check)
mise run fuzz    # every fuzz target briefly
```

The `vibe-check` job in CI also checks the commit messages and the pull request
title, and a known vulnerability in called code fails it even when the default
branch already has it.

CI also runs `mise run e2e:dex` (OIDC against a real Dex),
`mise run e2e:symbolon` (OIDC with a client key against a real symbolon),
`mise run e2e:k8s` (image, chart and Flux on k3d) and a release dry run (both
image platforms, chart package). `e2e:k8s` needs docker, or rootless podman
with its docker-compatible socket and the `cpuset` cgroup controller delegated
to your user. Chart changes are covered by `chart:lint`, `chart:validate` and
`chart:invariants`, all part of `check`.

- No file over 400 lines (`mise run file-length`). Split by responsibility;
  there is no exemption list for source files.
- Tests need no external infrastructure: use the fakes and `t.TempDir()`.
  Drive time through an injected clock, never `time.Sleep` for correctness.
- Line coverage of `internal/` stays at or above 80%.
- Every acceptance criterion in `docs/spec/12-acceptance.md` has a test named
  `TestAcceptance_<ID>`; `mise run acceptance:check` (part of `check`) fails
  on a criterion without a test, a test without a criterion, or one that
  skips itself unconditionally.
- `README.md` is the user documentation and is executed:
  `TestAcceptance_ReadmeOnly` (`test/e2e`) runs its commands and settings
  against the fakes, `e2e:k8s` applies its Flux manifests, and
  `internal/config/docs_test.go` holds its defaults to the code. Keep every
  section to about 15 lines; a command, flag, value or route it names must
  exist.
- Handle every error; wrap with `%w` and context. No `panic` outside `main`
  and tests.
- Git runs only through `internal/gitx`, with arguments after
  `--end-of-options`, never through a shell. Request input never becomes a
  filesystem path.
- No code path may accept a push or write to a mirror on behalf of a reader.
- The installation token must never reach a log line, error string, span
  attribute, argv, URL or file.
- Every metric is documented in `docs/observability.md`; a test enforces it.
- Prefer the standard library; a new dependency needs a reason in the PR.

## Commits

Commits MUST follow [Conventional Commits](https://www.conventionalcommits.org/)
with a scope, `type(scope): imperative outcome`, enforced by `convco` in hk
hooks and CI. Branches are `type/<issue>-kebab-outcome`. Pull requests are
squash-merged, so the PR title is the commit and must follow the same form.
Never push to `master` directly, never force-push, and add no tool attribution
trailers.

## Releases

release-please maintains a release pull request; merging it tags the version
and publishes the image and chart to ghcr.io. Never tag or bump by hand. That
pull request is opened with the workflow's own token, which GitHub does not
run CI for: close and reopen it once to run the checks before merging (or
add a `RELEASE_PLEASE_TOKEN` secret holding a token of a GitHub App or user).
