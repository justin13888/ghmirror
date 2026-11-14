//go:build unix

package cli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// A second `serve` on a data directory whose writer is alive cannot sync,
// maintain or prune: with the real wiring it runs no scheduler, asks GitHub
// nothing, and every handle it holds on the state DB and the repositories
// refuses to write (docs/spec/06-state.md). The engine-level half of this
// criterion is the test of the same name in internal/mirror.
func TestAcceptance_SingleWriter(t *testing.T) {
	f := newFixture(t) // the writer: it holds the lock, the state DB and a mirror
	ctx := context.Background()
	gh := fakegithub.New(t, clock.System{})
	gh.AddInstallation(1, "acme")
	gh.AddRepo(1, fakegithub.Repo{ID: 7, FullName: "Acme/Widget"})
	f.up.Commit("main", "three: something for a second writer to fetch")
	refs := func() string {
		t.Helper()
		res, err := f.git.Run(ctx, gitx.Cmd{Dir: f.repo.Path(), Args: []string{"for-each-ref"}})
		if err != nil {
			t.Fatal(err)
		}
		return string(res.Stdout)
	}
	refsBefore := refs()
	rowBefore, err := f.state.GetRepo(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}

	s := startServe(t, githubEnviron(gh, f.dir, "GHM_POLL_INTERVAL=1s"), wireServe, func(a *App) {
		a.lockWait = 0 // the writer is not going away: read-only at once
	})
	c := s.components()
	s.stderr.waitFor(t, `"msg":"all services started"`)

	if c.Writer() || c.Lock != nil {
		t.Fatal("the second process believes it is the writer")
	}
	if got := c.Services(); slices.Contains(got, SchedulerService) || !slices.Contains(got, PublicService) {
		t.Errorf("services of the second process = %v: it must serve, and must not run the scheduler", got)
	}
	if code, body := get(t, s.opsURL()+"/metrics"); code != 200 || !strings.Contains(body, "\nghmirror_writer 0\n") {
		t.Errorf("the second process does not report ghmirror_writer 0 (%d)", code)
	}

	// The state DB handle: read-only by construction, not by convention.
	if !c.State.ReadOnly() {
		t.Error("the second process holds a writable state DB handle")
	}
	now := f.clock.Now()
	stateWrites := map[string]error{
		"SetMeta":       c.State.SetMeta(ctx, "k", "v"),
		"SetStatus":     c.State.SetStatus(ctx, 7, state.StatusOrphaned, now),
		"RecordSuccess": c.State.RecordSuccess(ctx, 7, now, 1),
	}
	_, stateWrites["RecordFailure"] = c.State.RecordFailure(ctx, 7, now, "x", now)
	_, _, stateWrites["UpsertRepo"] = c.State.UpsertRepo(ctx, state.Discovered{ID: 99, FullName: "acme/new"}, state.StatusPending, now)
	for name, err := range stateWrites {
		if !errors.Is(err, state.ErrReadOnly) {
			t.Errorf("state %s in the second process: %v, want ErrReadOnly", name, err)
		}
	}

	// The repositories: no sync, no maintenance, no pruning, no removal.
	if !c.Mirrors.ReadOnly() {
		t.Error("the second process holds a writable repository store")
	}
	m, err := c.Mirrors.Open(7)
	if err != nil {
		t.Fatal(err)
	}
	_, syncErr := m.Sync(ctx, f.up.URL(), f.creds)
	_, pruneErr := m.ExpireArchive(ctx, now.AddDate(10, 0, 0))
	_, initErr := c.Mirrors.Init(ctx, 99)
	_, recoverErr := m.Recover(ctx)
	for name, err := range map[string]error{
		"Sync": syncErr, "Maintain": m.Maintain(ctx), "ExpireArchive": pruneErr,
		"Init": initErr, "Remove": c.Mirrors.Remove(ctx, 7), "Recover": recoverErr,
	} {
		if !errors.Is(err, mirror.ErrReadOnly) {
			t.Errorf("mirror %s in the second process: %v, want ErrReadOnly", name, err)
		}
	}

	s.cancel()
	if code := s.wait(); code != ExitOK {
		t.Fatalf("the second process: exit %d\n%s", code, s.stderr.String())
	}
	// It asked GitHub for nothing and changed nothing.
	if n := gh.Count(""); n != 0 {
		t.Errorf("the second process made %d GitHub API requests", n)
	}
	if got := refs(); got != refsBefore {
		t.Error("the second process changed the repository")
	}
	if row, err := f.state.GetRepo(ctx, 7); err != nil || row != rowBefore {
		t.Errorf("the second process changed the state DB: %+v, %v", row, err)
	}
	if _, err := f.state.GetRepo(ctx, 99); !errors.Is(err, state.ErrNotFound) {
		t.Errorf("the second process added a repository: %v", err)
	}
	if !f.lock.Held() || lockFree(t, f.dir) {
		t.Fatal("the second process took or released the writer's lock")
	}
	// The writer is unaffected: it syncs what the other could not.
	f.sync()
	if refs() == refsBefore {
		t.Error("the writer no longer syncs")
	}
}
