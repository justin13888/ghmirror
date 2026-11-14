//go:build unix

package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// fixture is a data directory with one mirrored repository, built the way
// serve builds it, whose writer (lock, state DB, mirror store) stays open
// for the whole test: the commands under test run next to a live writer.
type fixture struct {
	t       *testing.T
	dir     string
	environ []string
	clock   *clock.Fake
	git     *gitx.Runner
	state   *state.Store
	lock    *datadir.Lock
	up      *fakeupstream.Repo
	repo    *mirror.Repo
	creds   *gitx.Credentials

	// then is a moment between the two syncs; c1, old and tag are the tips
	// the mirror had at that moment.
	then         time.Time
	c1, old, tag string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{t: t, dir: t.TempDir(), clock: clock.NewFake(t0)}
	// The only configuration the read commands get.
	f.environ = []string{"GHM_DATA_DIR=" + f.dir}

	layout, err := datadir.Prepare(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := layout.Lock()
	if err != nil {
		t.Fatal(err)
	}
	f.lock = lock
	t.Cleanup(func() {
		if lock.Held() {
			_ = lock.Release()
		}
	})
	if f.state, err = state.Open(ctx, layout.StateDB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.state.Close() })
	f.git, err = gitx.New(gitx.Options{
		Home: layout.Home, TmpDir: layout.Tmp, WaitDelay: 2 * time.Second,
		ExtraEnv: []string{"GORACE=atexit_sleep_ms=0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := mirror.NewStore(mirror.Options{Root: layout.Repos, Git: f.git, Lock: lock, Clock: f.clock})
	if err != nil {
		t.Fatal(err)
	}

	server := fakeupstream.New(t)
	f.up = server.Create("widget")
	f.creds = &gitx.Credentials{
		Username: fakeupstream.DefaultUsername, Password: fakeupstream.DefaultPassword, Origin: gitx.Origin(server.URL),
	}
	if _, _, err := f.state.UpsertRepo(ctx, state.Discovered{ID: 7, InstallationID: 1, FullName: "Acme/Widget"}, state.StatusPending, t0); err != nil {
		t.Fatal(err)
	}
	// Known to the state DB, never cloned.
	if _, _, err := f.state.UpsertRepo(ctx, state.Discovered{ID: 8, InstallationID: 1, FullName: "acme/pending"}, state.StatusPending, t0); err != nil {
		t.Fatal(err)
	}
	if f.repo, err = store.Init(ctx, 7); err != nil {
		t.Fatal(err)
	}

	f.c1 = f.up.Commit("main", "one")
	f.old = f.up.Commit("topic", "topic, later rewritten")
	f.tag = f.up.AnnotatedTag("v1", f.c1, "v1")
	f.sync()
	f.then = f.clock.Now().Add(time.Minute)
	f.clock.Advance(time.Hour)
	f.up.ForcePush("topic", "rewritten")
	f.up.DeleteRef("refs/tags/v1")
	f.up.Commit("main", "two")
	f.up.Commit("later", "did not exist then")
	f.sync()
	return f
}

func (f *fixture) sync() {
	f.t.Helper()
	f.clock.Advance(10 * time.Second)
	if _, err := f.repo.Sync(context.Background(), f.up.URL(), f.creds); err != nil {
		f.t.Fatalf("sync: %v", err)
	}
}

func (f *fixture) run(args ...string) (int, string, string) {
	f.t.Helper()
	return runMain(f.t, f.environ, args...)
}

// thenMap is the ref map at f.then, as `refs-at` prints it.
func (f *fixture) thenMap() string {
	return "HEAD refs/heads/main\n" +
		f.c1 + " refs/heads/main\n" +
		f.old + " refs/heads/topic\n" +
		f.tag + " refs/tags/v1\n"
}

func rfc(t time.Time) string { return t.Format(time.RFC3339) }

func TestRefsAt(t *testing.T) {
	f := newFixture(t)

	code, out, errOut := f.run("refs-at", "acme/widget", rfc(f.then))
	if code != ExitOK || out != f.thenMap() {
		t.Fatalf("refs-at then: exit %d\nstdout:\n%s\nwant:\n%s\nstderr: %s", code, out, f.thenMap(), errOut)
	}
	// The snapshot it came from is named on stderr, with its time.
	if want := "Acme/Widget (id 7): snapshot "; !strings.HasPrefix(errOut, want) || !strings.Contains(errOut, " observed "+rfc(t0.Add(10*time.Second))) || strings.Count(errOut, "\n") != 1 {
		t.Errorf("stderr = %q", errOut)
	}

	// Any spelling of the name, the ~id form, a time zone offset, and
	// arguments after "--" resolve to the same map.
	offset := f.then.In(time.FixedZone("", 2*3600))
	for _, args := range [][]string{
		{"refs-at", "ACME/widget", rfc(f.then)},
		{"refs-at", "acme/widget~7", rfc(offset)},
		{"refs-at", "--", "acme/widget", rfc(f.then)},
	} {
		if code, got, errOut := f.run(args...); code != ExitOK || got != out {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, got, errOut)
		}
	}

	// Now: exactly upstream.
	code, out, _ = f.run("refs-at", "acme/widget", rfc(f.clock.Now()))
	var want strings.Builder
	want.WriteString("HEAD refs/heads/main\n")
	refs := f.up.Refs()
	for _, name := range []string{"refs/heads/later", "refs/heads/main", "refs/heads/topic"} {
		want.WriteString(refs[name] + " " + name + "\n")
	}
	if code != ExitOK || out != want.String() || len(refs) != 3 {
		t.Fatalf("refs-at now: exit %d\n%s\nwant\n%s", code, out, want.String())
	}

	failures := []struct {
		name string
		args []string
		want string
	}{
		{"before the first snapshot", []string{"refs-at", "acme/widget", rfc(t0.Add(-time.Hour))},
			"refs-at: Acme/Widget has no snapshot at or before 2025-12-31T23:00:00Z: that is before it was first mirrored"},
		{"unknown repository", []string{"refs-at", "acme/nope", rfc(f.then)}, `refs-at: unknown repository "acme/nope"`},
		{"unknown id", []string{"refs-at", "acme/widget~99", rfc(f.then)}, "unknown repository"},
		{"not a repository reference", []string{"refs-at", "../../etc", rfc(f.then)}, "unknown repository"},
		{"never cloned", []string{"refs-at", "acme/pending", rfc(f.then)}, "repository acme/pending (id 8, status pending) has no mirror on disk"},
		{"export before the first snapshot", []string{"export", "acme/widget", "--at", rfc(t0.Add(-time.Hour))}, "export: Acme/Widget has no snapshot at or before"},
		{"export unknown repository", []string{"export", "--at", rfc(f.then), "acme/nope"}, `export: unknown repository "acme/nope"`},
		{"export never cloned", []string{"export", "acme/pending", "--at", rfc(f.then)}, "has no mirror on disk"},
	}
	for _, tt := range failures {
		t.Run(tt.name, func(t *testing.T) {
			code, out, errOut := f.run(tt.args...)
			if code != ExitFailure || out != "" {
				t.Errorf("exit %d, stdout %q", code, out)
			}
			oneLine(t, errOut)
			if !strings.Contains(errOut, tt.want) {
				t.Errorf("stderr %q does not contain %q", errOut, tt.want)
			}
		})
	}
}

// The bundle `export` writes clones to exactly the ref map `refs-at` prints,
// while the writer holds the lock, with only GHM_DATA_DIR configured.
func TestExport(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	var bundle, errb bytes.Buffer
	args := []string{"ghmirror", "export", "acme/widget", "--at", rfc(f.then)}
	if code := Main(args, strings.NewReader(""), &bundle, &errb, f.environ); code != ExitOK || errb.Len() != 0 {
		t.Fatalf("export: exit %d, stderr %q", code, errb.String())
	}
	file := filepath.Join(t.TempDir(), "then.bundle")
	if err := os.WriteFile(file, bundle.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(t.TempDir(), "clone.git")
	if _, err := f.git.Run(ctx, gitx.Cmd{Args: []string{"clone", "--quiet", "--mirror", file, clone}}); err != nil {
		t.Fatalf("git clone from the exported bundle: %v", err)
	}
	in := func(args ...string) string {
		t.Helper()
		res, err := f.git.Run(ctx, gitx.Cmd{Dir: clone, Args: args})
		if err != nil {
			t.Fatalf("git %s in the clone: %v", args[0], err)
		}
		return string(res.Stdout)
	}
	in("fsck", "--strict")
	got := "HEAD " + in("symbolic-ref", "HEAD") + in("for-each-ref", "--format=%(objectname) %(refname)")
	if got != f.thenMap() {
		t.Fatalf("the clone of the bundle has\n%s\nwant the ref map at that time\n%s", got, f.thenMap())
	}
	if _, refsAt, _ := f.run("refs-at", "acme/widget", rfc(f.then)); refsAt != got {
		t.Fatalf("refs-at and the exported bundle disagree:\n%s\n%s", refsAt, got)
	}

	// Flag before the repository works too, and gives the same bytes.
	code, again, _ := f.run("export", "--at="+rfc(f.then), "acme/widget~7")
	if code != ExitOK || again != bundle.String() {
		t.Fatalf("export with the flag first: exit %d, %d bytes (want %d)", code, len(again), bundle.Len())
	}

	// A terminal never gets a bundle; nothing is even opened.
	var out bytes.Buffer
	errb.Reset()
	a := newApp(args, nil, &out, &errb, []string{"GHM_DATA_DIR=/nonexistent"})
	a.isTerminal = func(io.Writer) bool { return true }
	if code := a.Run(ctx); code != ExitUsage || out.Len() != 0 || !strings.Contains(errb.String(), "refusing to write a binary bundle to a terminal") {
		t.Fatalf("export to a terminal: exit %d, %d bytes, stderr %q", code, out.Len(), errb.String())
	}
	oneLine(t, errb.String())

	// Retention removes the tips upstream discarded: the snapshot is still
	// listed by refs-at, marked expired, and can no longer be exported.
	if _, err := f.repo.ExpireArchive(ctx, f.clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	code, stdout, errOut := f.run("export", "acme/widget", "--at", rfc(f.then))
	if code != ExitFailure || stdout != "" || !strings.Contains(errOut, "export: the snapshot of Acme/Widget at "+rfc(f.then)+" has expired") {
		t.Fatalf("export of an expired snapshot: exit %d, %d bytes, stderr %q", code, len(stdout), errOut)
	}
	oneLine(t, errOut)
	code, stdout, errOut = f.run("refs-at", "acme/widget", rfc(f.then))
	if code != ExitOK || stdout != f.thenMap() || !strings.Contains(errOut, "(expired: retention removed objects") {
		t.Fatalf("refs-at of an expired snapshot: exit %d, stderr %q\n%s", code, errOut, stdout)
	}
	// The current map is unaffected.
	if code, stdout, errOut = f.run("export", "acme/widget", "--at", rfc(f.clock.Now())); code != ExitOK || !strings.HasPrefix(stdout, "# v2 git bundle\n") {
		t.Fatalf("export now after retention: exit %d, stderr %q", code, errOut)
	}

	// A snapshot without refs has nothing to bundle.
	for name := range f.up.Refs() {
		f.up.DeleteRef(name)
	}
	f.sync()
	code, stdout, errOut = f.run("export", "acme/widget", "--at", rfc(f.clock.Now()))
	if code != ExitFailure || stdout != "" || !strings.Contains(errOut, "had no refs at") {
		t.Fatalf("export of an empty snapshot: exit %d, stderr %q", code, errOut)
	}
	if code, stdout, _ = f.run("refs-at", "acme/widget", rfc(f.clock.Now())); code != ExitOK || stdout != "" {
		t.Fatalf("refs-at of an empty snapshot: exit %d, stdout %q", code, stdout)
	}
}

func TestReadCommandsNeedADataDirectory(t *testing.T) {
	empty := t.TempDir()
	at := rfc(t0)
	tests := []struct {
		name    string
		environ []string
		want    string
	}{
		{"empty directory", []string{"GHM_DATA_DIR=" + empty}, empty + " is not a ghmirror data directory"},
		{"default directory", nil, "/data is not a ghmirror data directory"},
		{"relative directory", []string{"GHM_DATA_DIR=data"}, "GHM_DATA_DIR"},
		{"unknown variable", []string{"GHM_DATA_DIR=" + empty, "GHM_DATADIR=/x"}, "unknown environment variable(s): GHM_DATADIR"},
	}
	for _, tt := range tests {
		for _, args := range [][]string{{"refs-at", "a/b", at}, {"export", "a/b", "--at", at}} {
			t.Run(tt.name+"/"+args[0], func(t *testing.T) {
				code, out, errOut := runMain(t, tt.environ, args...)
				if code != ExitFailure || out != "" || !strings.Contains(errOut, tt.want) {
					t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
				}
				oneLine(t, errOut)
			})
		}
	}
	// A reader creates nothing.
	if entries, err := os.ReadDir(empty); err != nil || len(entries) != 0 {
		t.Fatalf("the read commands created %v in an empty directory (%v)", entries, err)
	}

	// A state DB that is not one is reported, not created over.
	layout := datadir.Paths(empty)
	if err := os.MkdirAll(layout.Internal, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(layout.StateDB, []byte("not sqlite"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := runMain(t, []string{"GHM_DATA_DIR=" + empty}, "refs-at", "a/b", at); code != ExitFailure || !strings.Contains(errOut, "refs-at: state:") {
		t.Fatalf("refs-at on a corrupt state DB: exit %d, stderr %q", code, errOut)
	}
}

func TestIsTerminal(t *testing.T) {
	if isTerminal(&bytes.Buffer{}) {
		t.Error("a buffer is a terminal")
	}
	file, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if isTerminal(file) {
		t.Error("a regular file is a terminal")
	}
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	if isTerminal(null) {
		t.Error("/dev/null is a terminal: `export > /dev/null` would be refused")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	if isTerminal(w) {
		t.Error("a pipe is a terminal")
	}
	closed, _ := os.Open(os.DevNull)
	_ = closed.Close()
	if isTerminal(closed) {
		t.Error("a closed file is a terminal")
	}
	// A pseudo-terminal, where the platform gives us one.
	if ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0); err == nil {
		defer func() { _ = ptmx.Close() }()
		if !isTerminal(ptmx) {
			t.Error("a pseudo-terminal is not a terminal")
		}
	}
}
