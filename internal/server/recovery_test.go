package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The recovery paths of docs/spec.md section 4, as a reader uses them over
// HTTP: after upstream force-pushed one branch and deleted another, the
// discarded tips are fetched by archive ref name and by SHA, and the bundle
// of the moment before clones to exactly the refs of that moment. The
// fetch staging refs stay invisible throughout.
func TestRecoveryOverHTTP(t *testing.T) {
	e := newEnv(t)
	e.up.Commit("doomed", "on a branch that will be deleted")
	e.Sync(1, e.up)
	ctx := context.Background()
	before := e.Clock.Now()
	want, _, err := e.Repo(1).RefsAt(ctx, before)
	if err != nil {
		t.Fatal(err)
	}
	oldMain, oldDoomed := want.Refs["refs/heads/main"], want.Refs["refs/heads/doomed"]

	newMain := e.up.ForcePush("main", "history rewritten")
	e.up.DeleteRef("refs/heads/doomed")
	e.Sync(1, e.up)
	archives, err := e.Repo(1).Archives(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byTip := map[string]string{}
	for _, a := range archives {
		byTip[a.OID] = a.Ref
	}
	if byTip[oldMain] == "" || byTip[oldDoomed] == "" {
		t.Fatalf("archive refs after the rewrite: %v", archives)
	}

	b := e.signIn()
	cred := b.mint()
	remote := e.cloneURL("Acme/Widget.git", cred)

	for _, version := range []string{"0", "2"} {
		t.Run("protocol "+version, func(t *testing.T) {
			// A clone sees the present only.
			clone := filepath.Join(t.TempDir(), "clone.git")
			e.mustGit("", version, "clone", "--quiet", "--bare", remote, clone)
			if got := e.mustGit(clone, version, "rev-parse", "refs/heads/main"); got != newMain {
				t.Fatalf("cloned main = %s, want %s", got, newMain)
			}
			if _, err := e.git(clone, version, "cat-file", "-e", oldMain+"^{commit}"); err == nil {
				t.Fatal("a plain clone already has the discarded tip")
			}

			// By archive ref name.
			for tip, ref := range map[string]string{oldMain: byTip[oldMain], oldDoomed: byTip[oldDoomed]} {
				dir := e.scratch()
				e.mustGit(dir, version, "fetch", "--quiet", remote, ref+":refs/heads/recovered")
				if got := e.mustGit(dir, version, "rev-parse", "refs/heads/recovered"); got != tip {
					t.Errorf("fetching %s gave %s, want %s", ref, got, tip)
				}
				e.mustGit(dir, version, "fsck", "--connectivity-only")
			}
			// By SHA.
			for _, tip := range []string{oldMain, oldDoomed} {
				dir := e.scratch()
				e.mustGit(dir, version, "fetch", "--quiet", remote, tip)
				e.mustGit(dir, version, "cat-file", "-e", tip+"^{commit}")
				e.mustGit(dir, version, "fsck", "--connectivity-only")
			}

			// The staging namespace is not advertised and not fetchable.
			listed := e.mustGit("", version, "ls-remote", remote)
			if !strings.Contains(listed, byTip[oldMain]) || strings.Contains(listed, "refs/ghmirror/incoming") {
				t.Errorf("ls-remote:\n%s", listed)
			}
			if _, err := e.git(e.scratch(), version, "fetch", "--quiet", remote, "refs/ghmirror/incoming/heads/main"); err == nil {
				t.Error("fetched a staging ref by name")
			}
		})
	}

	t.Run("bundle", func(t *testing.T) {
		p := b.get("/Acme/Widget/-/bundle?at=" + url.QueryEscape(before.Format(time.RFC3339)))
		if p.Status != http.StatusOK || !strings.HasPrefix(p.Body, "# v2 git bundle\n") ||
			!strings.Contains(p.Header.Get("Content-Disposition"), "Acme-Widget-") {
			t.Fatalf("bundle download: %d %v", p.Status, p.Header)
		}
		dir := t.TempDir()
		file := filepath.Join(dir, "at.bundle")
		if err := os.WriteFile(file, []byte(p.Body), 0o600); err != nil {
			t.Fatal(err)
		}
		clone := filepath.Join(dir, "clone.git")
		e.mustGit("", "2", "clone", "--quiet", "--mirror", file, clone)
		var wantRefs []string
		for _, name := range want.Names() {
			wantRefs = append(wantRefs, fmt.Sprintf("%s %s", want.Refs[name], name))
		}
		got := e.mustGit(clone, "2", "for-each-ref", "--format=%(objectname) %(refname)")
		if got != strings.Join(wantRefs, "\n") {
			t.Errorf("the bundle clones to:\n%s\nwant the refs at %s:\n%s", got, before, strings.Join(wantRefs, "\n"))
		}
		if head := e.mustGit(clone, "2", "symbolic-ref", "HEAD"); head != want.Head {
			t.Errorf("bundle HEAD = %q, want %q", head, want.Head)
		}
		e.mustGit(clone, "2", "fsck", "--connectivity-only")

		// The history page hands out the same recovery command.
		history := b.get("/Acme/Widget/-/history")
		if hint := "git fetch " + e.http.URL + "/Acme/Widget.git " + byTip[oldMain]; !strings.Contains(history.Body, hint) {
			t.Errorf("the history page lacks %q", hint)
		}
	})
}
