//go:build e2e && unix

package e2e

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// The real binary, logging at debug: over syncs that succeed and one that
// fails in git, no installation token is in anything it writes to stderr
// or stdout, in the argv of any process while git talks to upstream, or in
// any file of the data directory.
func TestAcceptance_TokenNeverLeaks(t *testing.T) {
	gh := fakegithub.New(t, clock.System{})
	up := fakeupstream.New(t)
	gh.ProtectUpstream(up)
	gh.AddInstallation(1, "acme")
	app := up.Create("acme/app")
	app.Commit("main", "one")
	gh.AddRepo(1, fakegithub.Repo{ID: 10, FullName: "acme/app"})
	// Listed by the API, unknown to the git server: its sync fails.
	gh.AddRepo(1, fakegithub.Repo{ID: 11, FullName: "acme/gone"})

	// While git talks to upstream, look at the argv of every process.
	var mu sync.Mutex
	var argv []byte
	up.OnRequest(func(fakeupstream.Request) {
		paths, _ := filepath.Glob("/proc/[0-9]*/cmdline")
		mu.Lock()
		defer mu.Unlock()
		for _, p := range paths {
			if b, err := os.ReadFile(p); err == nil {
				argv = append(append(argv, b...), '\n')
			}
		}
	})

	data := t.TempDir()
	p := serve(t, data,
		"GHM_APP_KEY_FILE="+gh.KeyFile(true), "GHM_GITHUB_API_URL="+gh.URL, "GHM_GITHUB_URL="+up.URL,
		"GHM_LOG_LEVEL=debug", "GHM_POLL_INTERVAL=1s")
	p.logs.waitFor(t, "synced")
	p.logs.waitFor(t, "sync failed")
	// A second round, with something new to fetch.
	app.Commit("main", "two")
	stop := time.After(deadline)
	for strings.Count(p.logs.String(), `"msg":"synced"`) < 2 {
		select {
		case <-p.logs.changed:
		case <-p.logs.ended:
			t.Fatalf("the process exited:\n%s", p.logs.String())
		case <-stop:
			t.Fatalf("no second sync within %s:\n%s", deadline, p.logs.String())
		}
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-p.exited:
		if err != nil {
			t.Fatalf("serve after SIGTERM: %v\n%s", err, p.logs.String())
		}
	case <-time.After(deadline):
		t.Fatalf("serve did not exit within %s of SIGTERM", deadline)
	}
	up.OnRequest(nil)

	// The test means something only if a token was issued and git used it.
	tokens := gh.Tokens()
	if len(tokens) == 0 {
		t.Fatal("no installation token was issued")
	}
	used := false
	for _, c := range up.Seen() {
		used = used || c.Password == tokens[0]
	}
	mu.Lock()
	seen := argv
	mu.Unlock()
	if !used || !bytes.Contains(seen, []byte("remote-http")) {
		t.Fatalf("git did not use the token (%v), or no git process was observed while it talked to upstream", used)
	}
	logs := p.logs.String()
	if !strings.Contains(logs, `"level":"DEBUG"`) {
		t.Fatalf("the debug records of git and the API are not in the log:\n%s", logs)
	}

	check := func(where string, haystack []byte) {
		t.Helper()
		for i, tok := range tokens {
			if bytes.Contains(haystack, []byte(tok)) {
				t.Errorf("installation token #%d appears in %s", i, where)
			}
		}
	}
	check("the binary's log (stderr)", []byte(logs))
	check("the binary's stdout", p.stdout.Bytes())
	check("the argv of a process", seen)
	files := 0
	err := filepath.WalkDir(data, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		check("the file "+path, content)
		return nil
	})
	if err != nil || files == 0 {
		t.Fatalf("walk the data directory: %d files, %v", files, err)
	}
}
