# ghmirror

Read-only GitHub mirror: continuously mirrors every repository a GitHub App can
read, keeps history upstream has discarded, and serves it over HTTP as a web
browser and `git clone`.

The design is in [docs/spec.md](docs/spec.md); what it reports about itself
and what to alert on is in [docs/observability.md](docs/observability.md).

## Deploy

One container, one volume, no database. Images are
`ghcr.io/justin13888/ghmirror:vX.Y.Z` (`linux/amd64`, `linux/arm64`); the
settings are listed in [docs/spec/10-config.md](docs/spec/10-config.md).

### Kubernetes with Flux

Create the namespace, the Secret with the GitHub App's private key, and a
pull secret for ghcr.io (a token with `read:packages`):

```bash
kubectl create namespace ghmirror
kubectl -n ghmirror create secret generic ghmirror-github-app \
  --from-file=private-key.pem=ghmirror-app.private-key.pem
kubectl -n ghmirror create secret docker-registry ghcr \
  --docker-server=ghcr.io --docker-username=<github-user> --docker-password=<token>
```

Commit these two objects to the repository Flux reconciles:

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
    persistence:
      size: 50Gi
```
<!-- flux-manifests:end -->

To expose it through a Gateway, add to `values` (or use `ingress.enabled`,
`ingress.host`):

```yaml
    httpRoute:
      enabled: true
      parentRefs:
        - name: <gateway>
          namespace: <gateway namespace>
      hostnames: [mirror.example.com]
```

The volume's size and StorageClass cannot be changed through the chart after
the first install. Every value is described in
[charts/ghmirror/values.yaml](charts/ghmirror/values.yaml); a missing or
unknown one fails with a message.

### Zitadel client

- Application type **Web**; authentication method **PKCE**. With **Basic**
  instead, put the client secret in a Secret (key `client-secret`) and set
  `oidc.clientSecret.existingSecret`.
- Redirect URI `<publicUrl>/auth/callback`; no post-logout URI is used.
- Scopes requested: `openid profile email`.
- `oidc.issuer` is your Zitadel instance URL, `oidc.clientId` the
  application's client ID. Who may sign in is decided in Zitadel: every user
  it signs in gets the same read-only access.

### Compose (podman or docker)

```bash
cp .env.example .env     # fill in the required settings
mkdir -p secrets         # put the App's private key in secrets/app.pem
podman unshare chown 65532:65532 secrets/app.pem   # docker: sudo chown ...
podman compose up -d     # or: docker compose up -d
```

[compose.yaml](compose.yaml) runs the image with a read-only root
filesystem, one named volume and a health check, and binds both ports to
loopback: put a TLS-terminating reverse proxy in front of port 8080.

## Development

Install [mise](https://mise.jdx.dev), then:

```bash
mise install          # pinned toolchain and git hooks
mise run check        # format, lint, tests, coverage, chart checks: the CI gate
mise run image        # build the container image (podman or docker)
mise run e2e          # the real binary against fake GitHub and git servers
mise run e2e:dex      # OIDC sign-in against a real Dex in a container
mise run e2e:k8s      # image + chart + Flux on a throwaway k3d cluster
```

`e2e:k8s` needs docker, or rootless podman with its docker-compatible socket
and the `cpuset` cgroup controller delegated to your user (k3s does not start
without it); CI runs it on every pull request.

## Releases

Releases are cut by merging the release pull request that release-please
keeps open: it bumps the chart, writes the changelog and tags `vX.Y.Z`, and
the same workflow run publishes the multi-arch image and the chart to
ghcr.io. Nothing is ever tagged by hand. That pull request is opened with
the workflow's own token, which GitHub does not run CI for: close and reopen
it once to run the checks before merging (or add a `RELEASE_PLEASE_TOKEN`
secret holding a token of a GitHub App or user, and CI runs by itself).

## License

AGPL-3.0-only. See [LICENSE](LICENSE).
