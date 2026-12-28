package lfs

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
	"github.com/justin13888/ghmirror/internal/testing/fixture"
)

// TestMain lets the test binary double as the askpass helper the sync
// engine hands upstream credentials through.
func TestMain(m *testing.M) {
	gitx.AskpassMain()
	os.Exit(m.Run())
}

type room struct{ full atomic.Bool }

func (r *room) Room(uint64) bool { return !r.full.Load() }

type env struct {
	*fixture.Env
	t     *testing.T
	up    *fakeupstream.Repo
	dir   *Dir
	guard *room
	m     *Mirror
	// refreshed counts the requests for new credentials.
	refreshed int
	password  string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Parallel()
	e := &env{Env: fixture.New(t), t: t, guard: &room{}, password: fakeupstream.DefaultPassword}
	e.up = e.Add(1, "acme/a")
	e.dir, _ = newDir(t)
	e.restart()
	return e
}

func (e *env) restart() {
	e.t.Helper()
	m, err := New(Options{
		State: e.State, Mirrors: e.Mirror, Storage: e.dir, Guard: e.guard,
		Clock: e.Clock, Rand: func() float64 { return 0 }, Metrics: e.Metrics,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := m.Recover(ctx); err != nil {
		e.t.Fatal(err)
	}
	e.m = m
}

func (e *env) sync() error {
	e.t.Helper()
	e.Sync(1, e.up)
	return e.m.Sync(ctx, 1, e.remote())
}

func (e *env) remote() Remote {
	return Remote{URL: e.up.URL(), Credentials: func(_ context.Context, stale *gitx.Credentials) (*gitx.Credentials, error) {
		if stale != nil {
			e.refreshed++
			e.password = fakeupstream.DefaultPassword
		}
		return &gitx.Credentials{Username: fakeupstream.DefaultUsername, Password: e.password}, nil
	}}
}

func (e *env) stored(content string) bool {
	e.t.Helper()
	_, err := NewReader(e.State, e.dir).Find(ctx, 1, object(content).OID)
	if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrNotStored) {
		e.t.Fatal(err)
	}
	return err == nil
}

func TestNewNeedsItsParts(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Error("New without options succeeded")
	}
}

// A refused token is replaced once; when the new one is refused as well,
// that is the failure.
func TestSyncRefreshesCredentials(t *testing.T) {
	e := newEnv(t)
	e.up.CommitLFS("main", "model", []byte("model"))
	e.password = "ghs_expired"
	if err := e.sync(); err != nil || e.refreshed != 1 || !e.stored("model") {
		t.Fatalf("%v, %d refreshes, stored %v", err, e.refreshed, e.stored("model"))
	}
	e.up.CommitLFS("main", "another", []byte("another"))
	e.Sync(1, e.up)
	e.Upstream.SetCredentials("nobody", "nothing")
	err := e.m.Sync(ctx, 1, e.remote())
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") || strings.Contains(err.Error(), e.password) {
		t.Fatalf("with refused credentials: %v", err)
	}
}

// Another repository finishes fetching an object after this one found it to be
// missing and before its turn to download comes.
func TestSyncAdoptsWhatAnotherFetched(t *testing.T) {
	e := newEnv(t)
	oid := e.up.CommitLFS("main", "model", []byte("model"))
	e.Sync(1, e.up)
	remote, asked := e.remote(), 0
	credentials := remote.Credentials
	// Asked for between the two.
	remote.Credentials = func(ctx context.Context, stale *gitx.Credentials) (*gitx.Credentials, error) {
		asked++
		staged, err := e.dir.Stage(ctx, object("model"), strings.NewReader("model"))
		if err != nil {
			return nil, err
		}
		defer staged.Discard()
		if err := staged.Commit(); err != nil {
			return nil, err
		}
		return credentials(ctx, stale)
	}
	if err := e.m.Sync(ctx, 1, remote); err != nil || asked != 1 || !e.stored("model") {
		t.Fatalf("%v, credentials asked for %d times, stored %v", err, asked, e.stored("model"))
	}
	if n := e.Upstream.LFSDownloads(oid); n != 0 {
		t.Errorf("downloaded %d times though it was stored", n)
	}
}

func TestSyncCanceled(t *testing.T) {
	e := newEnv(t)
	oid := e.up.CommitLFS("main", "model", []byte("model"))
	e.Sync(1, e.up)
	cctx, cancel := context.WithCancel(ctx)
	e.Upstream.OnLFSObject(func(string) { cancel() })
	if err := e.m.Sync(cctx, 1, e.remote()); !errors.Is(err, context.Canceled) {
		// The object may have been stored just before.
		if err != nil || !e.stored("model") {
			t.Fatalf("a canceled sync: %v", err)
		}
		return
	}
	e.Upstream.OnLFSObject(nil)
	if row, err := e.State.LFSRepo(ctx, 1); err != nil || row.FailCount != 0 {
		t.Errorf("a shutdown was recorded as a failure: %+v, %v", row, err)
	}
	if err := e.m.Sync(ctx, 1, e.remote()); err != nil || !e.stored("model") {
		t.Errorf("after the restart: %v, %d downloads", err, e.Upstream.LFSDownloads(oid))
	}
}

// A stored object whose file is gone is fetched again after a start; one in
// the directory that the state DB does not know is taken as it is.
func TestRecover(t *testing.T) {
	e := newEnv(t)
	lost, kept := e.up.CommitLFS("main", "lost", []byte("lost")), e.up.CommitLFS("main", "kept", []byte("kept"))
	if err := e.sync(); err != nil {
		t.Fatal(err)
	}
	if err := e.dir.Delete(ctx, lost); err != nil {
		t.Fatal(err)
	}
	// Until then a reader is told that it is not there.
	if _, err := NewReader(e.State, e.dir).Open(ctx, 1, lost); !errors.Is(err, ErrNotStored) {
		t.Errorf("an object without its file: %v", err)
	}
	if err := e.State.ForgetLFSObject(ctx, kept); err != nil {
		t.Fatal(err)
	}
	e.restart()
	if e.stored("lost") || !e.stored("kept") {
		t.Fatalf("after Recover: lost %v, kept %v", e.stored("lost"), e.stored("kept"))
	}
	if got := testutil.ToFloat64(e.Metrics.LFSBytes); got != 4 {
		t.Errorf("stored bytes = %v", got)
	}
	if err := e.sync(); err != nil || !e.stored("lost") {
		t.Fatalf("after the next sync: %v", err)
	}
	if n := e.Upstream.LFSDownloads(kept); n != 1 {
		t.Errorf("the kept object was downloaded %d times", n)
	}
}

// When history searched before cannot be found in what is mirrored now, all of
// it is searched again. The log says why if git failed to compare the two.
func TestWholeSearchLogsWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		searched func(e *env, first string) string
		failed   bool
	}{
		"git fails": {func(*env, string) string { return strings.Repeat("1", 40) }, true},
		// No tip leads to a tree by itself, so it counts as history that is gone.
		"not reachable": {func(e *env, first string) string { return e.up.Rev(first + "^{tree}") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.up.CommitLFS("main", "model", []byte("model"))
			first := e.up.Rev("refs/heads/main")
			e.up.CommitLFS("main", "another", []byte("another"))
			scan := state.LFSRepo{Tips: []string{tc.searched(e, first)}}
			if err := e.State.RecordLFSScan(ctx, 1, scan, nil, true); err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			e.m.log = slog.New(slog.NewTextHandler(&log, nil))
			if err := e.sync(); err != nil || !e.stored("model") || !e.stored("another") {
				t.Fatalf("%v, stored %v and %v", err, e.stored("model"), e.stored("another"))
			}
			if out := log.String(); !strings.Contains(out, "searching all of it again") ||
				strings.Contains(out, "error=") != tc.failed ||
				strings.Contains(out, "compare history of repository 1") != tc.failed {
				t.Errorf("logged %q, want an error: %v", out, tc.failed)
			}
		})
	}
}

func TestGuardStopsFetching(t *testing.T) {
	e := newEnv(t)
	e.guard.full.Store(true)
	e.up.CommitLFS("main", "model", []byte("model"))
	if err := e.sync(); err != nil || e.stored("model") {
		t.Fatalf("without room: %v, stored %v", err, e.stored("model"))
	}
	if got := testutil.ToFloat64(e.Metrics.LFSMissing.WithLabelValues(string(state.LFSDisk))); got != 1 {
		t.Errorf("missing for the disk = %v", got)
	}
	e.guard.full.Store(false)
	if err := e.sync(); err != nil || !e.stored("model") {
		t.Fatalf("with room again: %v", err)
	}
}

func TestBackoff(t *testing.T) {
	m := &Mirror{rand: func() float64 { return 0 }}
	for failures, want := range map[int]time.Duration{1: 30 * time.Second, 2: time.Minute, 4: 4 * time.Minute, 100: 30 * time.Minute} {
		if got := m.backoff(failures, errors.New("x")); got != want {
			t.Errorf("after %d failures: %s, want %s", failures, got, want)
		}
	}
	if got := m.backoff(1, &statusError{retryAfter: 10 * time.Minute}); got != 10*time.Minute {
		t.Errorf("with Retry-After: %s", got)
	}
	now := fixture.T0
	for next, want := range map[time.Time]bool{{}: true, now: true, now.Add(time.Minute): false, now.Add(48 * time.Hour): true} {
		if due(next, now) != want {
			t.Errorf("due(%s) = %v", next, !want)
		}
	}
}
