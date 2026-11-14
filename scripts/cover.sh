#!/bin/sh
# Run all tests with the race detector and fail if line coverage of the
# production packages under internal/ is below the given percentage.
# Test fakes (internal/testing/...) are not counted.
set -eu

min="${1:?usage: cover.sh <min-percent>}"
out="${COVER_OUT:-coverage.out}"

pkgs=$(go list ./internal/... | grep -v '/internal/testing' | paste -sd, -)
go test -race -count=1 -coverpkg="$pkgs" -coverprofile="$out" ./...

total=$(go tool cover -func="$out" | awk '/^total:/ { sub("%", "", $3); print $3 }')
echo "coverage: ${total}% of statements in internal/ (minimum ${min}%)"
awk -v t="$total" -v m="$min" 'BEGIN { exit (t + 0 >= m + 0) ? 0 : 1 }' || {
  echo "coverage: below the ${min}% minimum" >&2
  exit 1
}
