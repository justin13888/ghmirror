//go:build unix

package sched

import (
	"fmt"
	"path"
	"strings"
)

// Filter decides which listed repositories are mirrored (docs/spec/03-sync.md): include and exclude globs on the lower-cased owner/repo with
// path.Match semantics, exclude winning, plus the archived and fork
// switches.
type Filter struct {
	include      []string
	exclude      []string
	skipArchived bool
	skipForks    bool
}

// NewFilter builds a filter from the configuration values. Patterns are
// lower-cased; a malformed one is an error here rather than a pattern that
// silently never matches.
func NewFilter(include, exclude []string, skipArchived, skipForks bool) (Filter, error) {
	f := Filter{skipArchived: skipArchived, skipForks: skipForks}
	for _, set := range []struct {
		in  []string
		out *[]string
	}{{include, &f.include}, {exclude, &f.exclude}} {
		for _, p := range set.in {
			p = strings.ToLower(strings.TrimSpace(p))
			if _, err := path.Match(p, "owner/repo"); err != nil {
				return Filter{}, fmt.Errorf("sched: malformed glob %q", p)
			}
			*set.out = append(*set.out, p)
		}
	}
	return f, nil
}

// Match reports whether a repository is mirrored.
func (f Filter) Match(fullName string, archived, fork bool) bool {
	return f.Reason(fullName, archived, fork) == ""
}

// Reason says why a repository is not mirrored, for `ghmirror check`; ""
// when it is. It fails closed: a pattern that cannot be evaluated excludes
// when it is an exclude pattern and does not include when it is an include
// pattern.
func (f Filter) Reason(fullName string, archived, fork bool) string {
	switch {
	case archived && f.skipArchived:
		return "archived, and skip_archived is set"
	case fork && f.skipForks:
		return "a fork, and skip_forks is set"
	}
	name := strings.ToLower(fullName)
	for _, p := range f.exclude {
		if ok, err := path.Match(p, name); ok || err != nil {
			return "excluded by " + p
		}
	}
	for _, p := range f.include {
		if ok, err := path.Match(p, name); ok && err == nil {
			return ""
		}
	}
	return "matches no include glob"
}
