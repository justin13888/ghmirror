# ghmirror

Read-only GitHub mirror: continuously mirrors every repository a GitHub App can
read, keeps history upstream has discarded, and serves it over HTTP as a web
browser and `git clone`.

Under construction: the mirroring engine, the ops port and the deployment
artifacts below are in place; the web interface and `git clone` are landing.
The design is in [docs/spec.md](docs/spec.md).

## Deploy

ghmirror is one container with one volume and no database. It needs:

- a **GitHub App** with read access to the repositories to mirror
  (`ghmirror app-manifest` creates it and writes its ID and private key);
- an **OpenID Connect client** at your identity provider, with the redirect
  URI `<public URL>/auth/callback`;
- a volume for `/data`, on a real filesystem with working file locks.

Images are `ghcr.io/justin13888/ghmirror:vX.Y.Z` (also `X.Y` and `latest`),
for `linux/amd64` and `linux/arm64`. Every setting is in
[docs/spec/10-config.md](docs/spec/10-config.md).

### Kubernetes with Flux

The chart is published as an OCI artifact at
`oci://ghcr.io/justin13888/charts/ghmirror`. Create the namespace and the
Secret holding the App's private key (the chart never creates Secrets):

```bash
kubectl create namespace ghmirror
kubectl -n ghmirror create secret generic ghmirror-github-app \
  --from-file=private-key.pem=ghmirror-app.private-key.pem
```

Then commit these two objects to the repository Flux reconciles:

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
    github:
      appId: 123456
      privateKey:
        existingSecret: ghmirror-github-app
    oidc:
      issuer: https://id.example.com
      clientId: ghmirror
    persistence:
      size: 50Gi
```
<!-- flux-manifests:end -->

`mise run e2e:k8s` applies exactly this text to a real cluster, with only
the registry, the image and the test endpoints patched.

- **Reaching it.** The chart creates a ClusterIP Service `ghmirror` (port
  8080). Set `httpRoute.enabled` with `parentRefs` and `hostnames` for the
  Gateway API, or `ingress.enabled` with `host`; or route to the Service
  yourself. A clone is one long response: the HTTPRoute sets one-hour
  timeouts, and an Ingress needs its controller's equivalent annotations.
- **Confidential OIDC client.** Put the client secret in a Secret and set
  `oidc.clientSecret.existingSecret` (key `client-secret`).
- **Private registry.** While the packages are private, add a `secretRef`
  to the OCIRepository and `imagePullSecrets` to the values.
- **Monitoring.** `serviceMonitor.enabled` and `prometheusRule.enabled`
  create the Prometheus Operator objects for the alerts in
  [docs/observability.md](docs/observability.md). The unauthenticated ops
  port (9090: `/healthz`, `/readyz`, `/metrics`) is on its own Service,
  `ghmirror-ops`, which no route points at.
- **Isolation.** `networkPolicy.enabled` allows DNS and TCP 443 out, the
  mirror port in, and the ops port only from `networkPolicy.opsFrom`.
- **One replica, always.** The StatefulSet runs a single pod on a
  ReadWriteOnce volume; an update stops the old pod before starting the new
  one. The volume outlives the release (`helm uninstall` keeps the
  PersistentVolumeClaim `data-ghmirror-0`), and its size and StorageClass
  cannot be changed through the chart after the first install: grow the
  claim itself if the StorageClass allows expansion.
- Every value is described in
  [charts/ghmirror/values.yaml](charts/ghmirror/values.yaml); a missing
  required value or an unknown one fails the render with a message.

Without Flux: `helm install ghmirror oci://ghcr.io/justin13888/charts/ghmirror
--namespace ghmirror --values values.yaml` with the same values.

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
