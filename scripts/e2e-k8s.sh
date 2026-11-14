#!/usr/bin/env bash
# End-to-end on Kubernetes: build the image, package the chart, push both to
# a local registry, and deploy with Flux on a throwaway k3d cluster, the way
# README.md tells users to. Then check what the deployment promises
# (test/e2e/k8s/checks.sh).
#
#   mise run e2e:k8s
#
# Needs docker, or podman with its docker-compatible socket (k3d talks to
# either). E2E_KEEP=1 keeps the cluster for inspection; E2E_LOG_DIR is where
# diagnostics go when a check fails (default ./e2e-k8s-logs).
set -euo pipefail

cd "$(dirname "$0")/.."

cluster="${E2E_CLUSTER:-ghmirror-e2e}"
registry_port="${E2E_REGISTRY_PORT:-5111}"
log_dir="${E2E_LOG_DIR:-e2e-k8s-logs}"
k3s_image="docker.io/rancher/k3s:v1.37.2-k3s1"
# The version release-please gives the first release (release-please-config.json):
# the README's `semver: "0.x"` has to select it.
chart_version="0.1.0"
ns=ghmirror
work="$(mktemp -d)"
export KUBECONFIG="$work/kubeconfig"

# shellcheck source=test/e2e/k8s/checks.sh
. test/e2e/k8s/checks.sh

# --- container engine -------------------------------------------------------
if [ -z "${CONTAINER_ENGINE:-}" ]; then
  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    CONTAINER_ENGINE=docker
  elif command -v podman >/dev/null 2>&1; then
    CONTAINER_ENGINE=podman
  else
    fail "neither a working docker nor podman was found"
  fi
fi
export CONTAINER_ENGINE
push_flags=()
if [ "$CONTAINER_ENGINE" = podman ]; then
  # k3d speaks the Docker API: point it at podman's socket.
  sock="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}/podman/podman.sock"
  [ -S "$sock" ] || systemctl --user start podman.socket
  export DOCKER_HOST="unix://$sock" DOCKER_SOCK="$sock"
  push_flags=(--tls-verify=false)
fi

# --- teardown, always -------------------------------------------------------
cleanup() {
  status=$?
  trap - EXIT INT TERM
  if [ "$status" -ne 0 ]; then
    collect_logs "$log_dir" || true
    echo "e2e:k8s: FAILED; diagnostics are in $log_dir" >&2
  fi
  pkill -P $$ -f "port-forward" 2>/dev/null || true
  if [ "${E2E_KEEP:-}" = 1 ]; then
    echo "e2e:k8s: E2E_KEEP=1, the cluster stays: KUBECONFIG=$KUBECONFIG; remove it with: k3d cluster delete $cluster" >&2
  else
    k3d cluster delete "$cluster" >/dev/null 2>&1 || true
    rm -rf "$work"
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# --- cluster and registry ---------------------------------------------------
step "create the k3d cluster $cluster with a local registry"
k3d cluster delete "$cluster" >/dev/null 2>&1 || true
k3d cluster create "$cluster" \
  --image "$k3s_image" \
  --servers 1 --agents 0 --no-lb \
  --k3s-arg "--disable=traefik@server:0" \
  --registry-create "$cluster-registry:127.0.0.1:$registry_port" \
  --enforce-registry-port-match \
  --kubeconfig-update-default=false \
  --wait --timeout 240s
k3d kubeconfig write "$cluster" --output "$KUBECONFIG" >/dev/null
kubectl wait --for=condition=Ready node --all --timeout=120s

registry_container="$("$CONTAINER_ENGINE" ps --filter "label=k3d.role=registry" --filter "label=k3d.cluster=$cluster" --format '{{.Names}}' | head -n 1)"
[ -n "$registry_container" ] || registry_container="$("$CONTAINER_ENGINE" ps --filter "name=$cluster-registry" --format '{{.Names}}' | head -n 1)"
[ -n "$registry_container" ] || fail "the registry container was not found"
registry_ip="$("$CONTAINER_ENGINE" inspect --format "{{(index .NetworkSettings.Networks \"k3d-$cluster\").IPAddress}}" "$registry_container")"
[ -n "$registry_ip" ] || fail "the registry has no address on the cluster network"
registry_host="localhost:$registry_port"             # from this machine
registry_node="$registry_container:$registry_port"   # from the nodes (image pulls)
registry_pod="$registry_ip:$registry_port"           # from pods (Flux)
echo "registry: $registry_host (host), $registry_node (nodes), $registry_pod (pods)"

# --- images and chart -------------------------------------------------------
step "build and push the images"
VERSION=v$chart_version scripts/image.sh Containerfile "$registry_host/ghmirror:e2e"
scripts/image.sh test/e2e/fakes/Containerfile "$registry_host/ghmirror-fakes:e2e"
check_image "$registry_host/ghmirror:e2e" "v$chart_version"
"$CONTAINER_ENGINE" push "${push_flags[@]}" "$registry_host/ghmirror:e2e"
"$CONTAINER_ENGINE" push "${push_flags[@]}" "$registry_host/ghmirror-fakes:e2e"

step "package and push the chart as an OCI artifact"
helm package charts/ghmirror --version "$chart_version" --app-version "$chart_version" --destination "$work"
helm push "$work/ghmirror-$chart_version.tgz" "oci://$registry_host/charts" --plain-http

# --- Flux -------------------------------------------------------------------
step "install Flux (source-controller, helm-controller)"
flux install --components=source-controller,helm-controller --network-policy=false

# --- fakes and the Secrets the chart refers to ------------------------------
step "deploy the fake GitHub, git upstream and OIDC provider"
kubectl create namespace "$ns"
sed "s|__FAKES_IMAGE__|$registry_node/ghmirror-fakes:e2e|g" test/e2e/k8s/fakes.yaml | kubectl apply -f -
kubectl -n "$ns" rollout status deployment/fakes deployment/outsider --timeout=180s
fakes_admin /app-key.pem >"$work/private-key.pem"
grep -q "BEGIN RSA PRIVATE KEY" "$work/private-key.pem" || fail "the fakes did not hand out the App key"
kubectl -n "$ns" create secret generic ghmirror-github-app --from-file=private-key.pem="$work/private-key.pem"
kubectl -n "$ns" create secret generic ghmirror-oidc --from-literal=client-secret=e2e-k8s-client-secret

# --- the README's manifests -------------------------------------------------
step "apply the OCIRepository and HelmRelease from README.md"
mkdir "$work/flux"
awk '/flux-manifests:begin/ {on = 1; next} /flux-manifests:end/ {on = 0} on && !/^```/' README.md >"$work/flux/flux.yaml"
if ! grep -q "kind: OCIRepository" "$work/flux/flux.yaml" || ! grep -q "kind: HelmRelease" "$work/flux/flux.yaml"; then
  fail "README.md no longer holds the Flux manifests between the flux-manifests markers"
fi
for f in kustomization.yaml ocirepository-patch.yaml helmrelease-patch.yaml; do
  sed -e "s|__REGISTRY_POD__|$registry_pod|g" -e "s|__REGISTRY_NODE__|$registry_node|g" \
    "test/e2e/k8s/flux/$f" >"$work/flux/$f"
done
kubectl apply -k "$work/flux"

# --- checks -----------------------------------------------------------------
check_flux_ready
check_first_cycle
check_storage_and_hardening
check_network_policy
check_sigterm_through_init
check_restart_keeps_data
check_upgrade_through_flux
check_public_server
check_readme_commands

step "all checks passed"
