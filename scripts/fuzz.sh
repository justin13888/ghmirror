#!/bin/sh
# Run every fuzz target in the module for FUZZTIME each (default 10s).
set -eu

fuzztime="${FUZZTIME:-10s}"

go list ./... | while IFS= read -r pkg; do
  go test -list '^Fuzz' "$pkg" | grep '^Fuzz' | while IFS= read -r target; do
    echo "fuzz: $pkg $target ($fuzztime)"
    go test -run '^$' -fuzz "^${target}\$" -fuzztime "$fuzztime" "$pkg"
  done
done
