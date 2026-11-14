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
# newest one the pinned kubectl and k3s match.
kube_versions="${KUBE_VERSIONS:-1.29.0 1.37.0}"

# Built-in kinds are validated against the Kubernetes OpenAPI schemas
# kubeconform downloads by default. The three custom resources the chart can
# render (HTTPRoute, ServiceMonitor, PrometheusRule) are validated against
# the schemas the datreeio CRDs catalog generates from the upstream CRDs,
# pinned to a commit. No kind is skipped and missing schemas are an error.
crd_catalog_ref=89c736bdde38b5fecd0f8436ec5f3aa3679a3b86
crd_schemas="https://raw.githubusercontent.com/datreeio/CRDs-catalog/${crd_catalog_ref}/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json"

case "${1:-}" in
  lint)
    for values in "$chart"/ci/*-values.yaml; do
      echo "chart: lint $values"
      helm lint --strict --quiet "$chart" --values "$values"
    done
    ;;
  validate)
    for values in "$chart"/ci/*-values.yaml; do
      for version in $kube_versions; do
        echo "chart: validate $values against Kubernetes $version"
        helm template ghmirror "$chart" --namespace ghmirror --kube-version "$version" --values "$values" |
          kubeconform -strict -summary -kubernetes-version "$version" \
            -schema-location default -schema-location "$crd_schemas"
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
