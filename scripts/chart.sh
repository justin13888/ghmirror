#!/bin/sh
# Static checks of charts/ghmirror for every scenario in its ci/ directory.
#   scripts/chart.sh lint       helm lint --strict
#   scripts/chart.sh validate   helm template | kubeconform -strict
# and the two steps of a release:
#   scripts/chart.sh package <X.Y.Z>   package into ./dist and render it once
#   scripts/chart.sh push <X.Y.Z>      push the package to CHART_REGISTRY
set -eu

chart=charts/ghmirror

# The oldest Kubernetes the chart supports (Chart.yaml kubeVersion) and the
# newest one, which the pinned kubectl matches (k3s may trail by one minor).
kube_versions="${KUBE_VERSIONS:-1.29.0 1.38.0}"

# Every object is validated, in two passes, because kubeconform does not
# remember that a schema location lacks a kind and would ask it again on
# every run:
#   - built-in kinds against the Kubernetes OpenAPI schemas kubeconform
#     downloads by default;
#   - the three custom resources the chart can render against the schemas the
#     datreeio CRDs catalog generates from the upstream CRDs, pinned to a
#     commit.
# A kind in neither list is checked by both passes and fails the second one,
# so nothing is ever skipped silently; missing schemas are an error.
crd_kinds="HTTPRoute,ServiceMonitor,PrometheusRule"
builtin_kinds="StatefulSet,PersistentVolumeClaim,Service,ServiceAccount,Ingress,NetworkPolicy"
crd_catalog_ref=b2fda0af6c83ddb67f0f3190d0170c5daac622e6
crd_schemas="https://raw.githubusercontent.com/datreeio/CRDs-catalog/${crd_catalog_ref}/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json"

# Downloaded schemas are kept, so a second run needs no network.
schema_cache="${KUBECONFORM_CACHE:-.cache/kubeconform}"

case "${1:-}" in
  lint)
    for values in "$chart"/ci/*-values.yaml; do
      echo "chart: lint $values"
      helm lint --strict --quiet "$chart" --values "$values"
    done
    ;;
  validate)
    mkdir -p "$schema_cache"
    tmp="$(mktemp -d)"
    trap 'rm -rf "$tmp"' EXIT
    rendered="$tmp/rendered.yaml" # kubeconform only reads .yaml and .json files
    for values in "$chart"/ci/*-values.yaml; do
      for version in $kube_versions; do
        echo "chart: validate $values against Kubernetes $version"
        helm template ghmirror "$chart" --namespace ghmirror --kube-version "$version" --values "$values" >"$rendered"
        kubeconform -strict -summary -cache "$schema_cache" -kubernetes-version "$version" \
          -skip "$crd_kinds" "$rendered" | tee "$tmp/summary"
        if ! grep -Eq "Valid: [1-9]" "$tmp/summary"; then
          echo "chart: nothing was validated" >&2
          exit 1
        fi
        kubeconform -strict -summary -cache "$schema_cache" -schema-location "$crd_schemas" \
          -skip "$builtin_kinds" "$rendered"
      done
    done
    ;;
  package)
    version="${2:?usage: chart.sh package <version>}"
    mkdir -p dist
    helm package "$chart" --version "$version" --app-version "$version" --destination dist
    # What was packaged must still render.
    helm template ghmirror "dist/ghmirror-$version.tgz" --values "$chart/ci/minimal-values.yaml" >/dev/null
    ;;
  push)
    version="${2:?usage: chart.sh push <version>}"
    registry="${CHART_REGISTRY:?CHART_REGISTRY is not set (oci://host/path)}"
    # release-please bumps Chart.yaml in the release pull request; a release
    # whose chart says something else was not cut by it.
    if ! grep -q "^version: $version " "$chart/Chart.yaml"; then
      echo "chart: Chart.yaml is not at version $version; refusing to push" >&2
      exit 1
    fi
    host="${registry#oci://}"
    host="${host%%/*}"
    printf '%s' "${HELM_REGISTRY_PASSWORD:?HELM_REGISTRY_PASSWORD is not set}" |
      helm registry login "$host" --username "${HELM_REGISTRY_USERNAME:?HELM_REGISTRY_USERNAME is not set}" --password-stdin
    helm push "dist/ghmirror-$version.tgz" "$registry"
    ;;
  *)
    echo "usage: chart.sh lint|validate|package <version>|push <version>" >&2
    exit 2
    ;;
esac
