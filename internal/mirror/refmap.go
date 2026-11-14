package mirror

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
)

// Ref namespaces inside a mirror (docs/spec/02-data-layout.md).
const (
	headsPrefix    = "refs/heads/"
	tagsPrefix     = "refs/tags/"
	incomingPrefix = "refs/ghmirror/incoming/"
	archivePrefix  = "refs/ghmirror/archive/"
	logRef         = "refs/ghmirror/log"
)

// RefMap is the live ref map of a repository at one moment.
type RefMap struct {
	// Head is the ref HEAD points at, or "" when HEAD does not resolve.
	Head string
	// Refs maps full ref names (refs/heads/*, refs/tags/*) to object IDs.
	Refs map[string]string
}

// Equal reports whether two maps record the same refs and HEAD.
func (m RefMap) Equal(o RefMap) bool {
	return m.Head == o.Head && maps.Equal(m.Refs, o.Refs)
}

// Empty reports whether the map has no refs and no HEAD.
func (m RefMap) Empty() bool { return m.Head == "" && len(m.Refs) == 0 }

// Names returns the ref names in sorted order.
func (m RefMap) Names() []string {
	names := make([]string, 0, len(m.Refs))
	for name := range m.Refs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Encode renders the map as the `refs` file of a snapshot commit: an
// optional "HEAD <refname>" line, then "<sha> <refname>" lines sorted by
// ref name, each ending in a newline.
func (m RefMap) Encode() []byte {
	var b bytes.Buffer
	if m.Head != "" {
		b.WriteString("HEAD ")
		b.WriteString(m.Head)
		b.WriteByte('\n')
	}
	for _, name := range m.Names() {
		b.WriteString(m.Refs[name])
		b.WriteByte(' ')
		b.WriteString(name)
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// ParseRefMap decodes a `refs` file. It accepts exactly what Encode
// produces: anything else, including unsorted or duplicate names, is an
// error, so Encode(ParseRefMap(b)) == b for every accepted b.
func ParseRefMap(data []byte) (RefMap, error) {
	m := RefMap{Refs: map[string]string{}}
	if len(data) == 0 {
		return m, nil
	}
	if data[len(data)-1] != '\n' {
		return RefMap{}, errors.New("ref map: missing final newline")
	}
	lines := strings.Split(string(data[:len(data)-1]), "\n")
	prev := ""
	for i, line := range lines {
		left, name, ok := strings.Cut(line, " ")
		if !ok {
			return RefMap{}, fmt.Errorf("ref map: line %d: no separator", i+1)
		}
		if !validRefName(name) {
			return RefMap{}, fmt.Errorf("ref map: line %d: invalid ref name", i+1)
		}
		if i == 0 && left == "HEAD" {
			m.Head = name
			continue
		}
		if !validOID(left) {
			return RefMap{}, fmt.Errorf("ref map: line %d: invalid object ID", i+1)
		}
		if prev != "" && name <= prev {
			return RefMap{}, fmt.Errorf("ref map: line %d: ref names not strictly sorted", i+1)
		}
		prev = name
		m.Refs[name] = left
	}
	return m, nil
}

// validOID accepts a lower-case hex SHA-1 or SHA-256 object ID.
func validOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validRefName is a cheap structural check, not git's full rule set: the
// name is under refs/ and has none of the bytes that would break the
// line-oriented formats ghmirror writes.
func validRefName(s string) bool {
	if !strings.HasPrefix(s, "refs/") || len(s) == len("refs/") {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= ' ' || c == 0x7f {
			return false
		}
	}
	return true
}

// isLive reports whether a ref belongs to the mirrored namespaces.
func isLive(name string) bool {
	return strings.HasPrefix(name, headsPrefix) || strings.HasPrefix(name, tagsPrefix)
}
