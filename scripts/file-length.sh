#!/bin/sh
# Fail if a tracked text file exceeds MAX_LINES (default 400).
# With arguments, check only those paths (the pre-commit hook passes staged
# files); with none, check every tracked file.
set -eu

max="${MAX_LINES:-400}"

exempt() {
  case "$1" in
    LICENSE | go.sum | mise.lock | CHANGELOG.md) return 0 ;;
    *.pb.go | *_gen.go | */testdata/*) return 0 ;;
  esac
  return 1
}

if [ "$#" -gt 0 ]; then
  list() { printf '%s\n' "$@"; }
else
  list() { git ls-files; }
fi

status=0
list "$@" | while IFS= read -r f; do
  [ -f "$f" ] || continue
  exempt "$f" && continue
  # Skip binary files: grep -I treats them as non-matching.
  grep -Iq . "$f" 2>/dev/null || continue
  lines=$(wc -l <"$f")
  if [ "$lines" -gt "$max" ]; then
    echo "file-length: $f has $lines lines, limit is $max; split it" >&2
    echo fail
  fi
done | grep -q fail && status=1

exit "$status"
