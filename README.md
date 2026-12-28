# ghmirror

A read-only mirror of your GitHub repositories that you host yourself. It
keeps a continuously updated copy of every repository a GitHub App can read,
keeps what upstream later force-pushes or deletes, and serves all of it
behind your own sign-in.

- Mirrors everything the App can read, every 2 minutes; new repositories
  appear by themselves.
- History upstream discarded (force-pushes, deleted branches and tags) is
  kept for 365 days by default and can be browsed as snapshots.
- A read-only web browser and `git clone` over HTTPS, behind your OIDC
  provider. Nothing to install on clients.
- If you want: Git LFS objects, issues, pull requests, releases and their files.
- One container, one volume, SQLite inside it. No other service.
- Storage pages: what each organisation, repository and snapshot takes, and
  when retention frees it.
- Prometheus metrics, OpenTelemetry traces and ready-made alerts.

Setup is five steps: create a GitHub App, install it, create an OIDC client,
run ghmirror, sign in.

## 1. Create the GitHub App

This creates an App that can only read, and saves its ID and private key in
the current directory (`ghmirror-app-id`, `ghmirror-app.private-key.pem`):

```bash
podman login ghcr.io -u <github-user>    # password: a token with read:packages
podman run --rm --network host --user 0 -v "$PWD:/out:Z" \
  ghcr.io/justin13888/ghmirror:latest app-manifest --out /out
```

Open the URL it prints in a browser on the same machine and confirm on
GitHub. Add `--org <name>` to create the App in an organization, and
`--public` to mirror more than one account ([step 2](#2-install-the-app)).
`--network host` is required here: the command listens on loopback only, which
a published port cannot reach. With docker use `--user "$(id -u)"` instead of
`--user 0`.

Or by hand (Settings → Developer settings → GitHub Apps → New GitHub App):
turn Webhook **Active** off, set these, then generate a private key.

| Repository permission | Access |
|---|---|
| Contents | Read-only |
| Metadata | Read-only |
| Issues, Pull requests | Read-only, only to [archive them](#issues-pull-requests-and-releases) |

### Behind a published port

Where host networking does not reach your browser, as with Docker Desktop on
macOS and Windows, publish a port instead:

```bash
docker run --rm -p 127.0.0.1:8080:8080 -v "$PWD:/out" --user "$(id -u)" \
  ghcr.io/justin13888/ghmirror:latest app-manifest --out /out \
  --listen 0.0.0.0:8080 --allow-non-loopback --callback-url http://127.0.0.1:8080
```

Keep the `127.0.0.1` in `-p`: without it the command is open to your network
while it runs. GitHub's redirect carries a one-time code worth the App's
private key over plain HTTP, so `--callback-url <url>` takes only a loopback
address. For another host port, change it in `-p` and in the callback URL.

## 2. Install the App

Open the install link the command printed (or **Install App** on the App's
settings page) and select all repositories or only some: ghmirror mirrors
exactly what the App can read. The App is private unless you created it with
`--public`, so GitHub installs it only on the account that owns it. To mirror
other accounts or organizations with the same mirror it has to be public
(later: its settings → Advanced). Anyone can then install it, so set `include`
([Configuration](#configuration)) to your owners, or strangers' repositories
are mirrored too.

## 3. Create the OIDC client

Any OpenID Connect provider works. In Zitadel, add an application to a
project:

- Application type **Web**, authentication method **Basic**. Save the client
  secret it shows in a file named `oidc-client-secret`.
- Redirect URI `<publicUrl>/auth/callback`; no post-logout URI.
- ghmirror requests the scopes `openid profile email`. Optional: **User Info
  inside ID Token** saves the userinfo request it otherwise makes for the name.
- `oidc.issuer` is your Zitadel instance URL, `oidc.clientId` the
  application's client ID.

Who may sign in is decided in Zitadel alone: every user it signs in can read
everything mirrored. To limit it to users you grant the project, turn on the
project's **Check authorization on Authentication**.

### With a client key (FAPI 2.0)

A provider that enforces FAPI 2.0, such as symbolon, takes a key instead of
the secret. Set exactly one of the two:

- Make an Ed25519 key in PKCS #8 PEM: `openssl genpkey -algorithm ed25519`.
- Put it in a Secret under the key `client-key.pem` and set
  `oidc.clientKey.existingSecret` to its name, in place of
  `oidc.clientSecret`. `compose.yaml` says what to change there.
- `ghmirror check` ([Use it](#5-use-it)) prints the public key as a JSON Web
  Key. Register that at the provider; in symbolon it goes in the app's `keys`.

The provider must support `private_key_jwt`, pushed requests and DPoP with
EdDSA, and return `iss`. If its metadata says otherwise, ghmirror does not
start and names what is missing.

## 4. Run it

### Kubernetes with Flux

Create the namespace, the Secrets with the App's private key and the OIDC
client secret, and a pull secret for ghcr.io (a token with `read:packages`):

```bash
kubectl create namespace ghmirror
kubectl -n ghmirror create secret generic ghmirror-github-app \
  --from-file=private-key.pem=ghmirror-app.private-key.pem
kubectl -n ghmirror create secret generic ghmirror-oidc \
  --from-file=client-secret=oidc-client-secret
kubectl -n ghmirror create secret docker-registry ghcr \
  --docker-server=ghcr.io --docker-username=<github-user> --docker-password=<token>
```

Commit these two objects to the repository Flux reconciles (`appId` is the
number in `ghmirror-app-id`):

<!-- flux-manifests:begin -->
```yaml
apiVersion: source.toolkit.fluxcd.io/v1
kind: OCIRepository
metadata:
  name: ghmirror
  namespace: ghmirror
spec:
  interval: 1h
  url: oci://ghcr.io/justin13888/charts/ghmirror
  secretRef:
    name: ghcr
  layerSelector:
    mediaType: application/vnd.cncf.helm.chart.content.v1.tar+gzip
    operation: copy
  ref:
    semver: "0.x"
---
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: ghmirror
  namespace: ghmirror
spec:
  interval: 1h
  chartRef:
    kind: OCIRepository
    name: ghmirror
  values:
    publicUrl: https://mirror.example.com
    imagePullSecrets:
      - name: ghcr
    github:
      appId: 123456
      privateKey:
        existingSecret: ghmirror-github-app
    oidc:
      issuer: https://id.example.com
      clientId: "<client id>"
      clientSecret:
        existingSecret: ghmirror-oidc
    persistence:
      size: 50Gi
```
<!-- flux-manifests:end -->

`kubectl -n ghmirror get helmrelease,pod` shows the release and `ghmirror-0`
ready within a few minutes. Flux then follows new `0.x` releases by itself;
set `semver` to one version to upgrade when you choose.

To expose it through your Gateway, add to `values`. The Gateway terminates
TLS for the host in `publicUrl`, and its listener must allow routes from the
`ghmirror` namespace:

```yaml
    httpRoute:
      enabled: true
      parentRefs:
        - name: <gateway>
          namespace: <gateway namespace>
      hostnames: [mirror.example.com]
```

The volume can grow later but not shrink, and its StorageClass is fixed after
the first install: choose that now (see [Storage](#storage-and-retention)).
A missing or misspelled value fails the release with a message saying which.

### Compose (podman or docker)

In a checkout of this repository, behind a reverse proxy that terminates TLS
for `GHM_PUBLIC_URL` and forwards to `127.0.0.1:8080`:

```bash
cp .env.example .env    # set GHM_APP_ID, GHM_PUBLIC_URL, GHM_OIDC_ISSUER, GHM_OIDC_CLIENT_ID
mkdir -p secrets
cp ghmirror-app.private-key.pem secrets/app.pem
cp oidc-client-secret secrets/oidc-client-secret
podman unshare chown 65532:65532 secrets/*    # docker: sudo chown 65532:65532 secrets/*
podman compose up -d    # docker: docker compose up -d
```

## 5. Use it

Open the public URL and sign in. The front page lists every repository with
its sync state; **Status** shows the last sync cycle and anything failing.
The first cycle starts at once; until its first sync has finished a
repository is listed as *not mirrored yet* and `git clone` of it answers 503.

To clone, open **Clone credential** in the top bar and create one (valid 24
hours). Git asks for a user name, which can be anything, and a password,
which is the credential:

```bash
git clone https://mirror.example.com/<owner>/<repo>.git
```

For jobs, use [machine tokens](#unattended-clones) instead.

To see what would be mirrored and why a repository is skipped, without
waiting for a cycle (compose: `podman compose exec ghmirror ghmirror check`):

```bash
kubectl -n ghmirror exec ghmirror-0 -- ghmirror check
```

### Unattended clones

A job can clone with an access token from your OIDC provider as the password.
This is off until you set `oidc.machineAudience` (compose:
`GHM_OIDC_MACHINE_AUDIENCE`): a token must be issued for that audience and
unexpired, and any such token can read everything mirrored.

In Zitadel the audience is the ID of the project that holds the ghmirror
application, in quotes. Create a service user with a client secret and request a token by
client credentials with the scope
`urn:zitadel:iam:org:project:id:<project id>:aud`.

ghmirror asks the provider about each token (RFC 7662 introspection) and
remembers a yes for 60 seconds. Revoking one therefore takes up to a minute,
and while the provider is down git gets 503.

## 6. Recover something

A branch or tag was force-pushed or deleted: open the repository's
**History** tab. The entry for that change names the archived ref and shows
the command that fetches it:

```bash
git fetch https://mirror.example.com/<owner>/<repo>.git refs/ghmirror/archive/<timestamp>/heads/<branch>:refs/heads/recovered
```

The whole repository as it was at some time: in **History** open a snapshot
and choose **Download a bundle of this snapshot**, or ask for any time at
`https://mirror.example.com/<owner>/<repo>/-/bundle?at=2026-01-31T12:00:00Z`.
A bundle is one file that `git clone` accepts in place of a URL.

When the web interface is not available, the same from the pod (or, with
only `GHM_DATA_DIR` set, from a restored copy of the volume):

```bash
kubectl -n ghmirror exec ghmirror-0 -- ghmirror refs-at <owner>/<repo> 2026-01-31T12:00:00Z
kubectl -n ghmirror exec ghmirror-0 -- ghmirror export <owner>/<repo> --at 2026-01-31T12:00:00Z > repo.bundle
git clone repo.bundle
```

A read-only restore works. Without `.ghmirror/state.db` name the repository
by its GitHub ID, `'~<id>'`: its mirror is `repos/<id>.git`.

## Configuration

Under `values` of the HelmRelease. Everything else has a comment in
[values.yaml](charts/ghmirror/values.yaml).

| Value | Default | Meaning |
|---|---|---|
| `include` | `*/*` | `owner/repo` globs to mirror (`*` stays within a name; case is ignored) |
| `exclude` | none | Globs never to mirror; wins over `include` |
| `skipArchived` | `false` | Do not mirror archived repositories |
| `skipForks` | `false` | Do not mirror forks |
| `pollInterval` | `2m` | Time between sync cycles |
| `retention` | `365d` | How long discarded history is kept; `forever` keeps it all |
| `minFree` | `10%` | Syncing pauses below this much free space (or a size: `5GiB`) |
| `persistence.size` | `50Gi` | Size of the volume |
| `persistence.storageClass` | cluster default | StorageClass of the volume |
| `persistence.existingClaim` | none | Use this claim instead of one the chart makes |
| `lfs.enabled` | `false` | Mirror [Git LFS objects](#git-lfs) too |
| `archive.issues` | `false` | Archive [issues](#issues-pull-requests-and-releases) too |
| `archive.pulls` | `false` | Archive pull requests too |
| `archive.releases` | `false` | Archive releases and their files too |
| `otlp.endpoint` | none | Send traces here (OTLP/HTTP), e.g. `http://otel-collector:4318` |

```yaml
    include: ["my-org/*", "me/dotfiles"]
    exclude: ["my-org/scratch-*"]
    skipArchived: true
```

With compose the same settings are `GHM_*` variables in `.env`;
[.env.example](.env.example) lists them with their defaults.

## Storage and retention

- The repositories and a small SQLite file live in the one volume; only
  [Git LFS objects](#git-lfs) can have another. Size it for the sum of your
  repositories plus what gets rewritten.
- History that is still upstream is never removed. Discarded history expires
  after `retention`, and so does a repository that was deleted, excluded or
  taken from the App for that long.
- Below `minFree` free space syncing pauses and reading continues; it
  resumes by itself once there is room.
- Grow the volume by raising `persistence.size`, if your StorageClass allows
  expansion. With `persistence.existingClaim`, resize that claim yourself.
- Back up by snapshotting the volume (claim `data-ghmirror-0`; with compose
  the volume `ghmirror_data`) and, if LFS objects have their own, that one too
  (claim `ghmirror-lfs`; with compose what you mounted at `GHM_LFS_DIR`): it
  can hold objects GitHub no longer has. Nothing else holds state.
  Uninstalling the chart keeps both claims.

### Git LFS

Without `lfs.enabled` (compose: `GHM_LFS`) a clone gets the LFS pointer files
only. With it, ghmirror mirrors every LFS object that current or kept history
references, and `git clone` with git-lfs installed gets the files, with the
same password.

- The objects go on the same volume, or with `lfs.persistence.enabled` on one
  of their own, of `lfs.persistence.size`. Decide before you turn LFS on.
- `lfs.maxObject` and `lfs.maxTotal` limit one object and all together. What is
  over a limit, or would take the volume below `lfs.minFree`, waits; nothing
  is removed to make room. The repository's page says what is missing and why.
- An object is removed when `retention` has removed the last history that
  references it.

### Issues, pull requests and releases

With `archive.issues`, `archive.pulls` or `archive.releases` (compose:
`GHM_ARCHIVE_ISSUES` and so on) a repository gets a tab for each.

- Issues and pull requests need the App permission of that name:
  `app-manifest --issues --pulls` asks for them. For an App you have, add them in
  its settings and accept them on each installation. Releases need nothing more.
- Changes show within about an hour, deletions within a day. What was edited or
  deleted on GitHub stays readable for `retention`.
- It all goes on the data volume. The first read of a big repository waits for
  GitHub's API quota and can take hours.

### Upgrading from 0.1.0

Chart 0.1.0 let the StatefulSet make the claim, so later charts refuse to
upgrade it until you hand the claim over, once. The mirror keeps running meanwhile. Set
`persistence.size` to at least what `kubectl -n ghmirror get pvc` shows, then:

```bash
kubectl -n ghmirror annotate pvc data-ghmirror-0 helm.sh/resource-policy=keep \
  meta.helm.sh/release-name=ghmirror meta.helm.sh/release-namespace=ghmirror
kubectl -n ghmirror label pvc data-ghmirror-0 app.kubernetes.io/managed-by=Helm
kubectl -n ghmirror delete statefulset ghmirror --cascade=orphan
flux -n ghmirror reconcile helmrelease ghmirror --force
```

The last one retries the upgrade, which restarts the pod on the same volume.
Without Flux, run your `helm upgrade` instead; Helm 4 needs
`--server-side=true --force-conflicts` for it.

## Monitoring

With the Prometheus Operator, set `serviceMonitor.enabled: true` and
`prometheusRule.enabled: true` for scraping and the alerts. Otherwise scrape
`/metrics` on the `ghmirror-ops` Service, port 9090 (unauthenticated; never
expose it). [docs/observability.md](docs/observability.md) lists every
metric and alert, and what to do about each.

## Limits

- Not mirrored: [wikis](https://github.com/justin13888/ghmirror/issues/14), and of
  issues and pull requests the event timeline and attached images.
- GitHub only: [no other hosts](https://github.com/justin13888/ghmirror/issues/16).
- One replica. The chart enforces it; a second would only serve read-only.
- The volume must be block storage with working file locks, not NFS.
- Read-only: nothing can be pushed to the mirror.

## Development

Install [mise](https://mise.jdx.dev), then `mise install` (pinned tools and
git hooks) and `mise run check` (the whole gate, which CI runs through
[vibe-check](https://github.com/getkono/vibe-check)). `AGENTS.md` has the
conventions and `docs/spec.md` the design.

## License

AGPL-3.0-only. See [LICENSE](LICENSE).
