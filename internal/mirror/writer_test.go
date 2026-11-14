package mirror

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// Environment of the helper processes TestMain turns this binary into.
const (
	roleEnv = "GHM_TEST_ROLE"
	dataEnv = "GHM_TEST_DATA"
	urlEnv  = "GHM_TEST_URL"
)

// runRole is called from TestMain; it returns false in an ordinary test run.
func runRole() bool {
	switch os.Getenv(roleEnv) {
	case "second-process":
		problems := secondProcess(os.Getenv(dataEnv), os.Getenv(urlEnv))
		for _, p := range problems {
			fmt.Println("PROBLEM:", p)
		}
		fmt.Println("done")
	case "lock-holder":
		l, err := datadir.Prepare(os.Getenv(dataEnv))
		if err == nil {
			_, err = l.Lock()
		}
		if err != nil {
			fmt.Println("PROBLEM:", err)
			return true
		}
		fmt.Println("locked")
		_, _ = io.Copy(io.Discard, os.Stdin) // hold the lock until killed
	default:
		return false
	}
	return true
}

// secondProcess is everything a ghmirror process does when it starts while
// another one is the writer. It returns what went wrong.
func secondProcess(data, upstreamURL string) (problems []string) {
	ctx := context.Background()
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	refuse := func(what string, err error, want error) {
		if !errors.Is(err, want) {
			fail("%s was not refused: %v", what, err)
		}
	}

	l, err := datadir.Prepare(data)
	if err != nil {
		return []string{err.Error()}
	}
	// The real wiring: ask for the lock, build the store with whatever
	// came back. Not getting the lock is the only way to end up read-only,
	// and getting it the only way to end up writable.
	lock, lockErr := l.Lock()
	refuse("taking the writer lock", lockErr, datadir.ErrLocked)

	git, err := gitx.New(gitx.Options{Home: l.Home, TmpDir: l.Tmp, ExtraEnv: []string{"GORACE=atexit_sleep_ms=0"}})
	if err != nil {
		return append(problems, err.Error())
	}
	store, err := NewStore(Options{Root: l.Repos, Git: git, Lock: lock})
	if err != nil {
		return append(problems, err.Error())
	}
	if !store.ReadOnly() {
		fail("a second process got a writable store")
	}
	r, err := store.Open(1)
	if err != nil {
		return append(problems, err.Error())
	}
	creds := &gitx.Credentials{Username: fakeupstream.DefaultUsername, Password: fakeupstream.DefaultPassword}
	_, err = r.Sync(ctx, upstreamURL, creds)
	refuse("Sync", err, ErrReadOnly)
	refuse("Maintain", r.Maintain(ctx), ErrReadOnly)
	_, err = r.ExpireArchive(ctx, time.Now().Add(24*time.Hour))
	refuse("ExpireArchive", err, ErrReadOnly)
	_, err = r.Recover(ctx)
	refuse("Recover", err, ErrReadOnly)
	_, err = store.Init(ctx, 2)
	refuse("Init", err, ErrReadOnly)
	refuse("Remove", store.Remove(ctx, 1), ErrReadOnly)
	_, err = store.SweepTmp()
	refuse("SweepTmp", err, ErrReadOnly)
	refuse("RecoverAll", store.RecoverAll(ctx), ErrReadOnly)

	st, err := state.OpenReadOnly(ctx, l.StateDB)
	if err != nil {
		return append(problems, err.Error())
	}
	defer func() { _ = st.Close() }()
	refuse("state.RecordSuccess", st.RecordSuccess(ctx, 1, time.Now(), 1), state.ErrReadOnly)
	refuse("state.SetStatus", st.SetStatus(ctx, 1, state.StatusExpired, time.Now()), state.ErrReadOnly)

	// Serving still works.
	if live, err := r.Live(ctx); err != nil || len(live.Refs) == 0 {
		fail("Live = %v, %v", live, err)
	}
	if snaps, err := r.Snapshots(ctx, 0); err != nil || len(snaps) == 0 {
		fail("Snapshots = %v, %v", snaps, err)
	}
	if err := r.Bundle(ctx, io.Discard, time.Now().Add(1000*time.Hour)); err != nil {
		fail("Bundle: %v", err)
	}
	if repo, err := st.Resolve(ctx, "acme/app"); err != nil || repo.ID != 1 {
		fail("Resolve = %+v, %v", repo, err)
	}
	if _, err := l.SessionKey(); err != nil {
		fail("SessionKey: %v", err)
	}
	return problems
}

func helperProcess(t *testing.T, role, data, url string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), roleEnv+"="+role, dataEnv+"="+data, urlEnv+"="+url, "GORACE=atexit_sleep_ms=0")
	return cmd
}

func TestAcceptance_SingleWriter(t *testing.T) {
	e := newEnv(t) // takes the writer lock and builds the store with it
	ctx := context.Background()
	st, err := state.Open(ctx, e.layout.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if _, err := e.layout.SessionKey(); err != nil {
		t.Fatal(err)
	}

	u := e.up.Create("single")
	u.Commit("main", "one")
	old := u.Commit("topic", "old")
	r := e.repo(1)
	e.sync(r, u)
	u.ForcePush("topic", "new")
	u.Commit("main", "two")
	e.sync(r, u)
	if _, _, err := st.UpsertRepo(ctx, state.Discovered{ID: 1, InstallationID: 1, FullName: "acme/app"}, state.StatusPending, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	u.Commit("main", "three: something for the second process to try to sync")

	// Nothing but the store refers to the lock any more. It must survive
	// that: a lock that the garbage collector can take away is no lock.
	e.lock = nil
	for range 5 {
		runtime.GC()
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := e.layout.Lock(); !errors.Is(err, datadir.ErrLocked) {
		t.Fatalf("a second handle in the writer process got the lock: %v", err)
	}
	second, err := NewStore(Options{Root: e.layout.Repos, Git: e.git})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := second.Init(ctx, 2); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("a store built without the lock created a repository: %v", err)
	}

	// A real second process, while the first holds the lock.
	refsBefore := e.mustRun(r, "for-each-ref")
	rowBefore, err := st.GetRepo(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	out, err := helperProcess(t, "second-process", e.data, u.URL()).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "done" {
		t.Fatalf("second process: %v\n%s", err, out)
	}
	if got := e.mustRun(r, "for-each-ref"); got != refsBefore {
		t.Fatal("the second process changed the repository")
	}
	if !e.exists(r, old) || len(e.archives(r)) != 1 {
		t.Fatal("the second process pruned")
	}
	if rowAfter, err := st.GetRepo(ctx, 1); err != nil || rowAfter != rowBefore {
		t.Fatalf("the second process changed the state DB: %+v, %v", rowAfter, err)
	}
	if ids, err := e.store.IDs(); err != nil || !reflect.DeepEqual(ids, []int64{1}) {
		t.Fatalf("repositories after the second process: %v, %v", ids, err)
	}
	// The writer itself is unaffected.
	e.sync(r, u)
	e.assertMirrors(r, u)

	// Releasing the lock ends the store's time as the writer...
	if err := e.store.lock.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Sync(ctx, u.URL(), e.creds); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Sync after the lock was released: %v", err)
	}
	if !e.store.ReadOnly() {
		t.Fatal("the store still claims to be the writer")
	}

	// ...and the lock dies with its holder, however it dies.
	holder := helperProcess(t, "lock-holder", e.data, "")
	stdin, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stdin.Close() }()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "locked" {
		t.Fatalf("lock holder said %q, %v", line, err)
	}
	if _, err := e.layout.Lock(); !errors.Is(err, datadir.ErrLocked) {
		t.Fatalf("Lock while another process holds it: %v", err)
	}
	if err := holder.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = holder.Wait()
	relock, err := e.layout.Lock()
	if err != nil {
		t.Fatalf("Lock after the holder was killed: %v", err)
	}
	_ = relock.Release()
}

func TestAcceptance_StateLoss(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	st, err := state.Open(ctx, e.layout.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	u := e.up.Create("stateloss")
	c1 := u.Commit("main", "one")
	old := u.Commit("topic", "old")
	u.AnnotatedTag("v1", c1, "v1")
	r := e.repo(77)
	e.sync(r, u)
	then := e.clock.Now()
	e.clock.Advance(time.Hour)
	u.ForcePush("topic", "new")
	u.DeleteRef("refs/tags/v1")
	e.sync(r, u)
	if _, _, err := st.UpsertRepo(ctx, state.Discovered{ID: 77, InstallationID: 1, FullName: "acme/app"}, state.StatusPending, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSuccess(ctx, 77, e.clock.Now(), 1); err != nil {
		t.Fatal(err)
	}

	type view struct {
		live     RefMap
		archives []ArchiveRef
		snaps    []Snapshot
		then     RefMap
	}
	look := func(r *Repo) view {
		t.Helper()
		var v view
		var err error
		if v.live, err = r.Live(ctx); err != nil {
			t.Fatal(err)
		}
		if v.archives, err = r.Archives(ctx); err != nil {
			t.Fatal(err)
		}
		if v.snaps, err = r.Snapshots(ctx, 0); err != nil {
			t.Fatal(err)
		}
		if v.then, _, err = r.RefsAt(ctx, then); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := look(r)

	// The state DB is lost, with its WAL files.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(e.layout.StateDB + suffix); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}

	// Restart: a fresh, empty database; the repositories are still there.
	st, err = state.Open(ctx, e.layout.StateDB)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if repos, err := st.ListRepos(ctx, state.ListFilter{}); err != nil || len(repos) != 0 {
		t.Fatalf("new state DB is not empty: %v, %v", repos, err)
	}
	r = e.restart(77)
	if ids, err := e.store.IDs(); err != nil || !reflect.DeepEqual(ids, []int64{77}) {
		t.Fatalf("repositories on disk = %v, %v; discovery re-adopts from this list", ids, err)
	}
	if after := look(r); !reflect.DeepEqual(after, before) {
		t.Fatalf("history changed with the state DB gone:\n got %+v\nwant %+v", after, before)
	}
	if before.then.Refs["refs/heads/topic"] != old || len(before.archives) != 2 || len(before.snaps) != 2 {
		t.Fatalf("the test did not set up the history it means to check: %+v", before)
	}
	if err := e.clientFetch(r, before.archives[0].Ref+":refs/recovered/x"); err != nil {
		t.Fatalf("archive ref not fetchable after state loss: %v", err)
	}
	if err := r.Bundle(ctx, io.Discard, then); err != nil {
		t.Fatalf("bundle of the past after state loss: %v", err)
	}

	// Re-adopted, it syncs on as before.
	if _, _, err := st.UpsertRepo(ctx, state.Discovered{ID: 77, InstallationID: 1, FullName: "acme/app"}, state.StatusPending, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	u.Commit("main", "after the loss")
	e.sync(r, u)
	e.assertMirrors(r, u)
	if snaps, err := r.Snapshots(ctx, 0); err != nil || len(snaps) != 3 {
		t.Fatalf("snapshots after the next sync: %d, %v", len(snaps), err)
	}
}
