package mirror

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// staleFiles lists what a killed git can leave in the pack directory and
// next to refs.
func staleFiles(t *testing.T, r *Repo) []string {
	t.Helper()
	var found []string
	for _, pattern := range []string{"objects/pack/tmp_*", "objects/pack/*.keep", "refs/heads/*.lock", "*.lock"} {
		m, err := filepath.Glob(filepath.Join(r.Path(), pattern))
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, m...)
	}
	return found
}

// waitFor polls until cond holds. It waits on another process (git), which
// no clock can be injected into.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// killMidFetch SIGKILLs git (through the production cancellation path) while
// index-pack is receiving a pack, then recovers.
func killMidFetch(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("midfetch")
	u.Commit("main", "one")
	r := e.repo(1)
	e.sync(r, u)
	prev := e.live(r).Refs

	// A pack too large to arrive in one write: random bytes do not compress.
	big := make([]byte, 1<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	u.CommitContent("main", "big", big)
	// Git frames the pack in pkt-lines of up to 64 KiB, and index-pack only
	// starts once the first one is complete, so let a few through.
	stalled := e.up.StallFetchAfter(256 << 10)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := r.Sync(ctx, u.URL(), e.creds)
		done <- err
	}()
	<-stalled
	waitFor(t, "index-pack to create its temporary pack", func() bool {
		m, _ := filepath.Glob(filepath.Join(r.Path(), "objects/pack/tmp_pack_*"))
		return len(m) > 0
	})
	cancel() // gitx sends SIGKILL to the whole process group
	err := <-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("killed sync returned %v, want context.Canceled", err)
	}
	e.up.Release()

	stale := staleFiles(t, r)
	if len(stale) == 0 {
		t.Fatal("the kill left no stale files; the test no longer exercises recovery")
	}
	e.assertNothingLost(r, prev)

	e.reopen()
	r, err = e.store.Open(1)
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Recover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Tmp+res.Locks != len(stale) {
		t.Errorf("recovery removed %d tmp + %d lock files, want %d (%v)", res.Tmp, res.Locks, len(stale), stale)
	}
	if left := staleFiles(t, r); len(left) != 0 {
		t.Fatalf("stale files survive recovery: %v", left)
	}
	e.sync(r, u)
	e.assertMirrors(r, u)
	e.assertNothingLost(r, prev)
}

// killInsideRefTransaction SIGKILLs `git update-ref` while it holds ref
// locks, which leaves real *.lock files that block every later update.
func killInsideRefTransaction(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("reflock")
	c1 := u.Commit("main", "one")
	r := e.repo(1)
	e.sync(r, u)
	prev := e.live(r).Refs

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := e.git.Run(ctx, gitx.Cmd{
			Dir: r.Path(), Args: []string{"update-ref", "--stdin"}, Stdin: stdinR, Stdout: stdoutW,
		})
		_ = stdoutW.Close()
		done <- err
	}()
	if _, err := fmt.Fprintf(stdinW, "start\nupdate refs/heads/main %s %s\nprepare\n", c1, c1); err != nil {
		t.Fatal(err)
	}
	lines := bufio.NewScanner(stdoutR)
	for lines.Scan() {
		if strings.HasPrefix(lines.Text(), "prepare: ok") {
			break
		}
	}
	lock := filepath.Join(r.Path(), "refs/heads/main.lock")
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("prepared transaction holds no lock file: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("killed update-ref returned %v", err)
	}
	_ = stdinW.Close()
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("lock file did not survive the kill: %v", err)
	}

	// Without recovery the repository is stuck.
	u.Commit("main", "two")
	e.clock.Advance(10 * time.Second)
	if _, err := r.Sync(context.Background(), u.URL(), e.creds); err == nil {
		t.Fatal("sync succeeded although refs/heads/main is locked")
	}
	e.assertNothingLost(r, prev)

	r = e.restart(1)
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("stale lock survives recovery: %v", err)
	}
	e.sync(r, u)
	e.assertMirrors(r, u)
	e.assertNothingLost(r, prev)
}

func TestRecoverSweepsEveryKindOfStaleFile(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("sweep")
	u.Commit("main", "one")
	r := e.repo(1)
	e.sync(r, u)
	e.mustRun(r, "pack-refs", "--all")

	oid := e.live(r).Refs["refs/heads/main"]
	stale := []string{
		"HEAD.lock", "packed-refs.lock", "config.lock",
		"refs/heads/main.lock", "refs/ghmirror/incoming/heads/main.lock",
		"objects/pack/tmp_pack_AbCdEf", "objects/pack/tmp_idx_AbCdEf", "objects/pack/.tmp-123-pack-abc.pack",
		"objects/pack/pack-0000000000000000000000000000000000000000.keep",
		"objects/pack/multi-pack-index.lock",
		"objects/" + oid[:2] + "/tmp_obj_AbCdEf",
		"objects/tmp_objdir-incoming-AbCdEf/pack/tmp_pack_x",
	}
	for _, rel := range stale {
		path := filepath.Join(r.Path(), rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, err := r.Recover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Locks != 7 || res.Tmp != 5 {
		t.Errorf("removed %d locks and %d tmp, want 7 and 5", res.Locks, res.Tmp)
	}
	for _, rel := range stale {
		if _, err := os.Stat(filepath.Join(r.Path(), rel)); !os.IsNotExist(err) {
			t.Errorf("%s survives recovery", rel)
		}
	}
	// Real data is untouched.
	e.fsck(r)
	u.Commit("main", "two")
	e.sync(r, u)
	e.assertMirrors(r, u)
}

func TestStoreSweepsTemporaryRepositories(t *testing.T) {
	e := newEnv(t)
	e.repo(1)
	tmp := filepath.Join(e.data, "repos", "7.git.tmp")
	if err := os.MkdirAll(filepath.Join(tmp, "objects"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecoverAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("leftover %s survives startup recovery", tmp)
	}
	ids, err := e.store.IDs()
	if err != nil || len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("IDs = %v, %v", ids, err)
	}
	if _, err := e.store.Open(7); !errors.Is(err, ErrNotExist) {
		t.Fatalf("Open(7) = %v", err)
	}
}
