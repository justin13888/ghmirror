//go:build unix

package sched

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/githttp"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/retention"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
	"github.com/justin13888/ghmirror/internal/web"
)

// Below min_free nothing is fetched and nothing is repacked, readers are
// served as before, and syncing resumes by itself when space returns.
func TestAcceptance_DiskGuard(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	u := e.add(1, 10, "acme/app")
	e.healthy()
	e.assertMirrored(10, u)
	ctx := context.Background()
	passes := func() float64 { return testutil.ToFloat64(e.metrics.RetentionPasses.WithLabelValues("ok")) }
	maintained := func() float64 { return testutil.ToFloat64(e.metrics.Maintenance.WithLabelValues("ok")) }
	paused := func() float64 {
		return testutil.ToFloat64(e.metrics.Paused.WithLabelValues(retention.PauseReason))
	}
	if passes() != 1 || paused() != 0 {
		t.Fatalf("before: %v retention passes, paused gauge %v", passes(), paused())
	}

	before := u.Rev("refs/heads/main")
	u.Commit("main", "arrives while the disk is full")
	e.free.Store(99) // 9.9% of 1000, under the 10% threshold
	hits, maint := e.up.Hits(), maintained()
	for i := range 3 {
		res := e.cycle()
		if res.Paused != retention.PauseReason || res.Dispatched != 0 || res.Completed {
			t.Fatalf("cycle %d with a full disk = %+v", i, res)
		}
	}
	if e.up.Hits() != hits {
		t.Fatalf("upstream was contacted %d times while the guard was tripped", e.up.Hits()-hits)
	}
	if maintained() != maint {
		t.Fatal("maintenance ran while the guard was tripped")
	}
	// Tripping starts a retention pass at once, a day early; it does not
	// start one per cycle.
	if passes() != 2 {
		t.Fatalf("retention passes after the guard tripped = %v, want 2", passes())
	}
	st, err := e.s.Status(context.Background())
	if err != nil || st.PausedReason != retention.PauseReason || st.DiskFree != 99 || st.DiskTotal != 1000 {
		t.Fatalf("Status = %+v, %v", st, err)
	}
	if paused() != 1 || testutil.ToFloat64(e.metrics.DiskFree) != 99 || testutil.ToFloat64(e.metrics.DiskTotal) != 1000 {
		t.Fatal("disk metrics do not show the tripped guard")
	}
	// Serving continues, over HTTP, through the handlers readers reach: a
	// git client lists and clones the old tip, and the pages answer.
	served := httptest.NewServer(e.readers())
	defer served.Close()
	listed, err := e.git.Run(ctx, gitx.Cmd{Args: []string{"ls-remote", served.URL + "/acme/app.git", "refs/heads/main"}})
	if err != nil || !strings.HasPrefix(string(listed.Stdout), before+"\t") {
		t.Fatalf("ls-remote over HTTP while paused: %q, %v", listed.Stdout, err)
	}
	clone := filepath.Join(t.TempDir(), "clone.git")
	if _, err := e.git.Run(ctx, gitx.Cmd{Args: []string{"clone", "--quiet", "--bare", served.URL + "/acme/app.git", clone}}); err != nil {
		t.Fatalf("clone over HTTP while paused: %v", err)
	}
	if got, err := e.git.Run(ctx, gitx.Cmd{Dir: clone, Args: []string{"rev-parse", "refs/heads/main"}}); err != nil || strings.TrimSpace(string(got.Stdout)) != before {
		t.Fatalf("the clone made while paused has main at %q, %v; want %s", got.Stdout, err, before)
	}
	for _, page := range []string{"/", "/acme/app", "/acme/app/-/commits/main", "/-/status"} {
		resp, err := http.Get(served.URL + page) //nolint:noctx // a test against a local server
		if err != nil {
			t.Fatal(err)
		}
		text, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s while paused: %d", page, resp.StatusCode)
		}
		if page == "/-/status" && !strings.Contains(string(text), retention.PauseReason) {
			t.Errorf("the status page does not say why syncing is paused:\n%s", text)
		}
	}
	if e.status(10) != state.StatusOK {
		t.Fatalf("status while paused = %s", e.status(10))
	}

	// Space returns: the same scheduler resumes, no restart.
	e.free.Store(100)
	if res := e.healthy(); res.OK != 1 {
		t.Fatalf("cycle after space returned = %+v", res)
	}
	e.assertMirrored(10, u)
	if paused() != 0 {
		t.Fatal("paused gauge still set")
	}

	// The disk fills while a repository is being fetched, on a day its
	// maintenance is due: what was fetched is recorded, the repack (which
	// needs room) is skipped, and it runs once there is room again.
	e.clock.Advance(maintenanceInterval)
	u.Commit("main", "arrives as the disk fills")
	e.up.OnRequest(func(r fakeupstream.Request) {
		if r.Command == "fetch" {
			e.free.Store(99)
		}
	})
	maint = maintained()
	res := e.cycle()
	e.up.OnRequest(nil)
	if res.OK != 1 || res.Failed != 0 {
		t.Fatalf("cycle during which the disk filled = %+v", res)
	}
	e.assertMirrored(10, u)
	if maintained() != maint {
		t.Fatalf("maintenance ran %v times below min_free", maintained()-maint)
	}
	if res := e.cycle(); res.Paused != retention.PauseReason || maintained() != maint {
		t.Fatalf("cycle after the disk filled = %+v, %v maintenance runs", res, maintained()-maint)
	}
	e.free.Store(500)
	u.Commit("main", "with room again")
	e.healthy()
	if maintained() != maint+1 {
		t.Fatalf("maintenance runs once there is room again = %v, want 1", maintained()-maint)
	}
}

// readers is what serves readers, without the authentication in front of
// it: the smart-HTTP handler for git requests and the HTML handler for the
// rest, over the same state DB and repositories the scheduler writes.
func (e *env) readers() http.Handler {
	e.t.Helper()
	git, err := githttp.New(githttp.Options{State: e.state, Mirror: e.mirrors, Git: e.git, Metrics: e.metrics})
	if err != nil {
		e.t.Fatal(err)
	}
	pages, err := web.New(web.Options{
		PublicURL: "https://mirror.example", State: e.state, Mirror: e.mirrors, Clock: e.clock, Metrics: e.metrics,
		Status: statusSource{e},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if githttp.Match(r).Kind != githttp.KindNone {
			git.ServeHTTP(w, r)
			return
		}
		pages.ServeHTTP(w, r)
	})
}

// statusSource feeds the status page from the scheduler, as serve does.
type statusSource struct{ e *env }

func (s statusSource) SyncStatus(ctx context.Context) (web.SyncStatus, error) {
	st, err := s.e.s.Status(ctx)
	if err != nil {
		return web.SyncStatus{}, err
	}
	return web.SyncStatus{LastCycle: st.LastCycleAt, PausedReason: st.PausedReason, Counts: st.Counts}, nil
}
