package githttp

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// A repository whose first sync has not completed must not clone as an
// empty repository with exit 0 (issue #22): git gets 503 with Retry-After
// until a sync has succeeded. One that is empty upstream, and was synced,
// still clones as what it is.
func TestNeverSyncedRepositoryIsNotServed(t *testing.T) {
	e := newEnv(t, Options{})
	ctx := context.Background()

	// 2: discovered, its first sync failed after the mirror was created.
	failing := e.Add(2, "acme/failing")
	failing.Commit("main", "one")
	if _, err := e.Mirror.Init(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := e.State.RecordFailure(ctx, 2, e.Clock.Now(), "could not read from remote", e.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	// 3: discovered, nothing on disk yet.
	e.Add(3, "acme/pending")
	// 4: excluded by a filter, never cloned: not "not yet", just absent.
	e.Add(4, "acme/skipped")
	if err := e.State.SetStatus(ctx, 4, state.StatusSkipped, e.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	// 5: empty upstream, synced successfully.
	e.Sync(5, e.Add(5, "acme/empty"))
	// 6: mirrored, but the state DB was lost since: no recorded success.
	adopted := e.Add(6, "acme/adopted")
	tip := adopted.Commit("main", "kept")
	repo, err := e.Mirror.Init(ctx, 6)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Sync(ctx, adopted.URL(), &gitx.Credentials{
		Username: fakeupstream.DefaultUsername, Password: fakeupstream.DefaultPassword,
	}); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"acme/failing", "acme/pending"} {
		before := testutil.ToFloat64(e.Metrics.UploadPack.WithLabelValues("unsynced"))
		for _, version := range []string{"", "version=2"} {
			resp, body := do(t, http.MethodGet, e.url(name+".git/info/refs?service=git-upload-pack"), map[string]string{"Git-Protocol": version})
			if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" ||
				!strings.Contains(body, "not been mirrored yet") || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
				t.Errorf("%s info/refs (%q): %d, Retry-After %q, %q", name, version, resp.StatusCode, resp.Header.Get("Retry-After"), body)
			}
		}
		resp, _ := do(t, http.MethodPost, e.url(name+".git/git-upload-pack"), map[string]string{"Content-Type": contentTypeRequest})
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
			t.Errorf("%s upload-pack: %d, Retry-After %q", name, resp.StatusCode, resp.Header.Get("Retry-After"))
		}
		if got := testutil.ToFloat64(e.Metrics.UploadPack.WithLabelValues("unsynced")) - before; got != 3 {
			t.Errorf("%s: %v requests counted as unsynced, want 3", name, got)
		}
		dir := filepath.Join(t.TempDir(), "clone.git")
		if _, err := e.client("", "2", "clone", "--quiet", "--bare", e.url(name+".git"), dir); err == nil {
			t.Errorf("%s: git clone of a repository that was never synced succeeded", name)
		}
	}
	if resp, _ := do(t, http.MethodGet, e.url("acme/skipped.git/info/refs?service=git-upload-pack"), nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a skipped repository without data: %d, want 404", resp.StatusCode)
	}

	// Empty upstream: an empty clone is the right answer.
	if got := e.refs(e.clone("2", e.url("acme/empty.git"))); got != "" {
		t.Errorf("clone of an empty repository has refs:\n%s", got)
	}
	// Data on disk counts, whatever the state DB remembers.
	if got := e.mustClient(e.clone("2", e.url("acme/adopted.git")), "2", "rev-parse", "refs/heads/main"); got != tip {
		t.Errorf("clone of the adopted repository: main = %s, want %s", got, tip)
	}

	// The first sync succeeds: it is served from then on.
	e.Sync(2, failing)
	if got := e.mustClient(e.clone("2", e.url("acme/failing.git")), "2", "rev-parse", "refs/heads/main"); got != failing.Rev("refs/heads/main") {
		t.Errorf("clone after the first successful sync: main = %s", got)
	}
}
