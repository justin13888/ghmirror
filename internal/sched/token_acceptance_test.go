//go:build unix

package sched

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// The scheduler and the GitHub client are where installation tokens are
// requested, cached, handed to git, replaced and scrubbed from errors. Over
// cycles that succeed, fail in git, lose their token to a revocation and an
// expiry, and fail at the API, no token reaches a log line of any
// component, a span, an error stored in the state DB, or a file of the
// data directory. (The engine below, and argv, are the test of the same
// name in internal/mirror; the real binary's is in test/e2e.)
func TestAcceptance_TokenNeverLeaks(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	e.gh.AddInstallation(2, "other")
	app, broken, tool := e.add(1, 10, "acme/app"), e.add(1, 11, "acme/broken"), e.add(2, 20, "other/tool")
	e.healthy()

	// A sync that fails in git, where the URL and the credential are closest.
	broken.Rename("acme/elsewhere")
	app.Commit("main", "two")
	if res := e.cycle(); res.Failed != 1 {
		t.Fatalf("cycle with a broken upstream = %+v", res)
	}
	// Tokens revoked under the cache: git is refused, the token replaced.
	e.gh.RevokeTokens()
	app.Commit("main", "three")
	tool.Commit("main", "two")
	e.cycle()
	// Tokens that expire, and a token endpoint that fails for a while.
	e.gh.SetTokenLifetime(11 * time.Minute)
	e.gh.RevokeTokens()
	e.cycle()
	e.clock.Advance(time.Hour)
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.AccessTokens, Status: 500, Times: 2})
	app.Commit("main", "four")
	e.cycle()
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Repositories, Installation: 2, Status: 502})
	e.cycle()
	e.clock.Advance(MaxBackoff)
	e.cycle()
	e.assertMirrored(10, app)
	e.assertMirrored(20, tool)
	if err := e.trace.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The test means something only if tokens were issued, replaced and used.
	tokens := e.gh.Tokens()
	if len(tokens) < 4 {
		t.Fatalf("only %d tokens were issued: the test did not exercise replacement", len(tokens))
	}
	used := map[string]bool{}
	for _, c := range e.up.Seen() {
		used[c.Password] = true
	}
	for _, tok := range tokens[:2] {
		if !used[tok] {
			t.Fatal("upstream never saw one of the first tokens: git did not use them")
		}
	}
	logs := e.logs.String()
	for _, want := range []string{`"msg":"synced"`, `"msg":"sync failed"`} {
		if !strings.Contains(logs, want) {
			t.Fatalf("the scheduler did not log %s: the test covers too little\n%s", want, logs)
		}
	}

	check := func(where string, data []byte) {
		t.Helper()
		for i, tok := range tokens {
			if bytes.Contains(data, []byte(tok)) {
				t.Errorf("installation token #%d appears in %s", i, where)
			}
		}
	}
	check("a log line of the scheduler", []byte(logs))
	check("a log line of the GitHub client, git or the mirror", []byte(e.all.String()))
	var spans strings.Builder
	for _, s := range e.spans.GetSpans() {
		fmt.Fprintln(&spans, s.Name, s.Attributes, s.Status.Description, s.Events)
	}
	if !strings.Contains(spans.String(), "repository sync") || !strings.Contains(spans.String(), "github ") {
		t.Fatalf("no scheduler or API spans were recorded:\n%.2000s", spans.String())
	}
	check("a span", []byte(spans.String()))
	rows, err := e.state.ListRepos(context.Background(), state.ListFilter{})
	if err != nil {
		t.Fatal(err)
	}
	failed := false
	for _, r := range rows {
		check("the last error of "+r.FullName+" in the state DB", []byte(r.LastError))
		failed = failed || r.LastError != ""
	}
	if !failed {
		t.Fatal("no repository has a recorded error: the scrubbed text was never stored")
	}
	st, err := e.s.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	check("the status the web interface shows", fmt.Appendf(nil, "%+v", st))
	// Every file of the data directory: repositories, state DB, HOME, TMPDIR.
	files := 0
	err = filepath.WalkDir(e.layout.Root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		check("the file "+path, data)
		check("a file name", []byte(path))
		return nil
	})
	if err != nil || files == 0 {
		t.Fatalf("walk the data directory: %d files, %v", files, err)
	}
}
