#!/bin/sh
# Build a container image with podman or docker, whichever exists.
#   scripts/image.sh [<containerfile> [<tag>]]
# CONTAINER_ENGINE overrides the choice; VERSION is baked into the binary and
# the image's version label.
set -eu

file="${1:-Containerfile}"
tag="${2:-${IMAGE:-localhost/ghmirror:dev}}"

engine="${CONTAINER_ENGINE:-}"
if [ -z "$engine" ]; then
  for candidate in podman docker; do
    if command -v "$candidate" >/dev/null 2>&1; then
      engine="$candidate"
      break
    fi
  done
fi
if [ -z "$engine" ]; then
  echo "image: neither podman nor docker is installed" >&2
  exit 1
fi

exec "$engine" build --file "$file" --tag "$tag" --build-arg "VERSION=${VERSION:-}" .
