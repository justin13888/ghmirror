// Package lfs mirrors Git LFS objects: it finds the pointer files in a
// repository's kept history, fetches the objects they name from upstream,
// stores each once, serves them to readers of a repository that references
// them, and removes the ones nothing references any more (docs/spec/, sections
// 2, 3, 5 and 7).
package lfs

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// pointerLimit is the size a pointer file is smaller than, by the Git LFS
	// specification.
	pointerLimit = 1024
	// maxObjectSize is beyond anything a pointer can honestly claim. It keeps
	// sums of sizes far away from overflowing.
	maxObjectSize = 1 << 50
	oidLength     = 64
)

// pointerVersions are the version lines of a pointer file: the current one
// and the two names the format had before.
var pointerVersions = []string{
	"version https://git-lfs.github.com/spec/v1",
	"version https://hawser.github.com/spec/v1",
	"version http://git-media.io/v/2",
}

// ParsePointer reads a pointer file; ok is false for any other content. The
// pointer of an empty file names no object and is not ok either.
func ParsePointer(content []byte) (o state.LFSObject, ok bool) {
	if len(content) >= pointerLimit || !bytes.HasPrefix(content, []byte("version ")) {
		return o, false
	}
	lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
	known := false
	for _, v := range pointerVersions {
		known = known || strings.TrimSuffix(lines[0], "\r") == v
	}
	if !known {
		return o, false
	}
	haveSize := false
	for _, line := range lines[1:] {
		key, value, found := strings.Cut(strings.TrimSuffix(line, "\r"), " ")
		if !found {
			return o, false
		}
		switch key {
		case "oid":
			hash, isSHA := strings.CutPrefix(value, "sha256:")
			if !isSHA || !ValidOID(hash) || o.OID != "" {
				return o, false
			}
			o.OID = hash
		case "size":
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 || n > maxObjectSize || haveSize {
				return o, false
			}
			o.Size, haveSize = n, true
		}
	}
	return o, o.OID != "" && o.Size > 0
}

// ValidOID reports whether s is a SHA-256 in lower-case hex. Only such a
// string ever becomes part of a path or a URL.
func ValidOID(s string) bool {
	if len(s) != oidLength {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
