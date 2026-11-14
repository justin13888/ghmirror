package githttp

import (
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// A real git client clones and fetches over both protocol versions, with
// and without the ".git" suffix, and ends up with exactly upstream's refs.
func TestCloneAndFetch(t *testing.T) {
	e := newEnv(t, Options{})
	for _, tc := range []struct{ name, version, repo string }{
		{"v2", "2", "Acme/Widget.git"},
		{"v0", "0", "Acme/Widget.git"},
		{"v2 without suffix", "2", "acme/widget"},
		{"v0 by id", "0", "acme/widget~1.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := e.clone(tc.version, e.url(tc.repo))
			if got, want := e.refs(dir), e.upstreamRefs(); got != want {
				t.Fatalf("cloned refs:\n%s\nwant:\n%s", got, want)
			}
			e.mustClient(dir, tc.version, "fsck", "--connectivity-only")
		})
	}

	dir := e.clone("2", e.url("Acme/Widget.git"))
	tip := e.up.Commit("main", "third")
	e.Sync(1, e.up)
	for _, version := range []string{"0", "2"} {
		e.mustClient(dir, version, "fetch", "--quiet", "origin", "+refs/heads/*:refs/heads/*")
		if got := e.mustClient(dir, version, "rev-parse", "refs/heads/main"); got != tip {
			t.Fatalf("protocol %s: main = %s after fetch, want %s", version, got, tip)
		}
	}
}

func TestShallowAndPartialClone(t *testing.T) {
	e := newEnv(t, Options{})
	for _, version := range []string{"0", "2"} {
		shallow := e.clone(version, e.url("Acme/Widget.git"), "--depth=1", "--single-branch", "--branch=main")
		if n := e.mustClient(shallow, version, "rev-list", "--count", "main"); n != "1" {
			t.Errorf("protocol %s: shallow clone has %s commits on main, want 1", version, n)
		}
		partial := e.clone(version, e.url("Acme/Widget.git"), "--filter=blob:none")
		missing := e.mustClient(partial, version, "rev-list", "--objects", "--missing=print", "main")
		if !strings.Contains(missing, "\n?") {
			t.Errorf("protocol %s: partial clone has every blob:\n%s", version, missing)
		}
	}
}

// The fetch staging namespace is neither advertised nor fetchable by name.
func TestIncomingRefsAreHidden(t *testing.T) {
	e := newEnv(t, Options{})
	// They exist in the mirror: the sync staged them there.
	staged, err := e.Git.Run(t.Context(), gitx.Cmd{
		Dir:  e.Repo(1).Path(),
		Args: []string{"for-each-ref", "--format=%(refname)", "--end-of-options", "refs/ghmirror/incoming"},
	})
	if err != nil || !strings.Contains(string(staged.Stdout), "refs/ghmirror/incoming/heads/main") {
		t.Fatalf("mirror has no staged refs: %q, %v", staged.Stdout, err)
	}
	for _, version := range []string{"0", "2"} {
		listed := e.mustClient("", version, "ls-remote", e.url("Acme/Widget.git"))
		if !strings.Contains(listed, "refs/heads/main") || strings.Contains(listed, "incoming") {
			t.Errorf("protocol %s: ls-remote:\n%s", version, listed)
		}
		dir := e.clone(version, e.url("Acme/Widget.git"))
		_, err := e.client(dir, version, "fetch", "--quiet", "origin", "refs/ghmirror/incoming/heads/main")
		if err == nil {
			t.Errorf("protocol %s: fetched a hidden ref by name", version)
		}
	}
}
