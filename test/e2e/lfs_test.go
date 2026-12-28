//go:build e2e && unix

package e2e

import (
	"bytes"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
	"github.com/justin13888/ghmirror/test/e2e/relay"
)

// The real git-lfs against the real binary: a clone gets the files, not the
// pointers, with the credential git asks for; so does a checkout of archived
// history whose object upstream has lost; and `git lfs push` is refused.
func TestLFSCloneWithTheRealClient(t *testing.T) {
	if out, err := exec.Command("git", "lfs", "version").CombinedOutput(); err != nil {
		t.Fatalf("git-lfs is not installed (mise install): %v\n%s", err, out)
	}
	gh := fakegithub.New(t, clock.System{})
	up := fakeupstream.New(t)
	gh.ProtectUpstream(up)
	gh.AddInstallation(1, "acme")
	u := up.Create("acme/app")
	discarded := bytes.Repeat([]byte("discarded\x00"), 40_000)
	current := bytes.Repeat([]byte("current\x00"), 300_000)
	lost := u.CommitLFS("main", "one", discarded)
	oldTip := u.Rev("main")
	gh.AddRepo(1, fakegithub.Repo{ID: 10, FullName: "acme/app"})
	idp := fakeoidc.New(t)

	door := relay.New(t)
	base := "http://" + door.Addr()
	// The objects go to a directory that is not in the data directory.
	data, objects := t.TempDir(), filepath.Join(t.TempDir(), "disk")
	p := serve(t, data,
		"GHM_APP_KEY_FILE="+gh.KeyFile(true), "GHM_GITHUB_API_URL="+gh.URL, "GHM_GITHUB_URL="+up.URL,
		"GHM_PUBLIC_URL="+base, "GHM_POLL_INTERVAL=1s", "GHM_LFS=true", "GHM_LFS_DIR="+objects,
		"GHM_OIDC_ISSUER="+idp.URL, "GHM_OIDC_CLIENT_ID="+idp.ClientID, "GHM_OIDC_CLIENT_SECRET_FILE="+idp.ClientSecretFile(t))
	door.To(p.public)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Jar: jar, Timeout: deadline}
	// until polls the other process for a page that matches.
	until := func(path string, want *regexp.Regexp) string {
		t.Helper()
		stop := time.Now().Add(deadline)
		for {
			body := getPage(t, browser, base+path).body
			if m := want.FindStringSubmatch(body); m != nil {
				return m[len(m)-1]
			}
			if time.Now().After(stop) {
				t.Fatalf("%s does not match %s within %v:\n%s\n%s", path, want, deadline, body, p.logs.String())
			}
			time.Sleep(50 * time.Millisecond) // polling another process
		}
	}
	p.logs.waitFor(t, "synced")
	stored := func(n string) {
		t.Helper()
		stop := time.Now().Add(deadline)
		for !strings.Contains(getPage(t, browser, "http://"+p.addr+"/metrics").body, "\nghmirror_lfs_objects "+n+"\n") {
			if time.Now().After(stop) {
				t.Fatalf("%s objects are not stored within %v:\n%s", n, deadline, p.logs.String())
			}
			time.Sleep(50 * time.Millisecond) // polling another process
		}
	}
	stored("1")
	if info, err := os.Stat(filepath.Join(objects, "objects", lost[:2], lost[2:4], lost)); err != nil || info.Size() != int64(len(discarded)) {
		t.Errorf("the object in GHM_LFS_DIR: %v", err)
	}
	if _, err := os.Stat(filepath.Join(data, "lfs")); !os.IsNotExist(err) {
		t.Errorf("the data directory has an lfs directory too: %v", err)
	}
	cred := mintCredential(t, browser, base)

	// The user's side: git asks for the password, and git-lfs is installed.
	home := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(home, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	askpass := write("askpass", "#!/bin/sh\necho '"+cred+"'\n", 0o700)
	attributes := write("attributes", "*.txt filter=lfs -text\n", 0o600)
	lfs := []string{
		"-c", "core.askPass=" + askpass, "-c", "core.attributesFile=" + attributes,
		"-c", "filter.lfs.process=git-lfs filter-process", "-c", "filter.lfs.required=true",
		"-c", "filter.lfs.smudge=git-lfs smudge -- %f", "-c", "filter.lfs.clean=git-lfs clean -- %f",
	}
	run := func(dir string, args ...string) (string, error) {
		return git(t, dir, append(append([]string{}, lfs...), args...)...)
	}
	holds := func(dir string, content []byte) {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(dir, "*.txt"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no files in the clone: %v", err)
		}
		for _, f := range files {
			if got, err := os.ReadFile(f); err == nil && bytes.Equal(got, content) {
				return
			}
		}
		t.Errorf("no file of %v has the %d bytes of the object", files, len(content))
	}

	first := filepath.Join(t.TempDir(), "first")
	if out, err := run("", "clone", "--quiet", base+"/acme/app.git", first); err != nil {
		t.Fatalf("clone: %v\n%s\n%s", err, out, p.logs.String())
	}
	holds(first, discarded)

	// Upstream discards that commit and loses its object.
	u.ForcePush("main", "rewritten")
	u.CommitLFS("main", "two", current)
	u.DropLFS(lost)
	stored("2")
	archiveRef := until("/acme/app/-/history", regexp.MustCompile(`(refs/ghmirror/archive/\d+/heads/main)`))

	second := filepath.Join(t.TempDir(), "second")
	if out, err := run("", "clone", "--quiet", base+"/acme/app.git", second); err != nil {
		t.Fatalf("second clone: %v\n%s", err, out)
	}
	holds(second, current)
	if out, err := run(second, "fetch", "--quiet", "origin", archiveRef+":refs/heads/recovered"); err != nil {
		t.Fatalf("fetch %s: %v\n%s", archiveRef, err, out)
	}
	if got, _ := git(t, second, "rev-parse", "recovered"); got != oldTip {
		t.Fatalf("recovered = %q, want %s", got, oldTip)
	}
	if out, err := run(second, "checkout", "--quiet", "recovered"); err != nil {
		t.Fatalf("checkout of the archived commit: %v\n%s", err, out)
	}
	holds(second, discarded)

	// Uploads are refused, whatever the credential.
	if out, err := run(second, "lfs", "push", "--all", "origin"); err == nil || !strings.Contains(out, "read-only") {
		t.Errorf("git lfs push: %v\n%s", err, out)
	}
	if leaked := up.LFSLeaked(); len(leaked) != 0 {
		t.Errorf("the token went to the object store: %d requests", len(leaked))
	}
	for _, secret := range append(gh.Tokens(), cred) {
		if strings.Contains(p.logs.String(), secret) {
			t.Fatal("a token or credential is in the logs")
		}
	}
}
