package mirror

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// pidRecorder is a stand-in for git that notes "<subcommand> <pid>" and then
// becomes the real git (same PID, and so the same process group ID), so a
// test can SIGKILL a child the way the kernel or an operator would.
func pidRecorder(t *testing.T, pidFile string) string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s %%s\\n' \"$1\" \"$$\" >>'%s'\nexec '%s' \"$@\"\n", pidFile, realGit)
	path := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // an executable test script
		t.Fatal(err)
	}
	return path
}

// pidOf returns the PID of the most recent run of a git subcommand.
func pidOf(t *testing.T, pidFile, subcommand string) int {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid := 0
	for line := range strings.SplitSeq(string(data), "\n") {
		if name, p, ok := strings.Cut(line, " "); ok && name == subcommand {
			pid, _ = strconv.Atoi(p)
		}
	}
	if pid == 0 {
		t.Fatalf("no %s process was recorded", subcommand)
	}
	return pid
}

type killMode int

const (
	// sigkill: the fetch's process group gets SIGKILL from outside, as the
	// OOM killer or a container runtime would send it.
	sigkill killMode = iota
	// cancelled: the sync's context is cancelled, so gitx stops the child.
	cancelled
)

// killMidFetch stops a fetch while index-pack is receiving a pack. With
// restart, the process "comes back" and startup recovery cleans up; without,
// the very same *Repo must work again on its next sync.
func killMidFetch(t *testing.T, mode killMode, restart bool) {
	e := newEnv(t)
	pidFile := filepath.Join(t.TempDir(), "pids")
	e.git = e.runner(pidRecorder(t, pidFile))
	e.reopen()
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
	switch mode {
	case sigkill:
		if err := syscall.Kill(-pidOf(t, pidFile, "fetch"), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err == nil || errors.Is(err, context.Canceled) {
			t.Fatalf("sync whose fetch was SIGKILLed returned %v", err)
		}
		if len(staleFiles(t, r)) == 0 {
			t.Fatal("SIGKILL left no stale files; the test no longer exercises the sweep")
		}
	case cancelled:
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled sync returned %v, want context.Canceled", err)
		}
	}
	e.up.Release()
	e.assertNothingLost(r, prev)

	if restart {
		stale := staleFiles(t, r)
		e.reopen()
		var err error
		if r, err = e.store.Open(1); err != nil {
			t.Fatal(err)
		}
		res, err := r.Recover(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if res.Tmp+res.Locks != len(stale) {
			t.Errorf("recovery removed %d tmp + %d lock files, want %d (%v)", res.Tmp, res.Locks, len(stale), stale)
		}
	}
	// Without a restart nothing but the next sync itself cleans up.
	e.sync(r, u)
	if left := staleFiles(t, r); len(left) != 0 {
		t.Fatalf("stale files survive: %v", left)
	}
	e.assertMirrors(r, u)
	e.assertNothingLost(r, prev)
}

// killInsideRefTransaction SIGKILLs `git update-ref` while it holds ref
// locks, which leaves real *.lock files. The sync that runs into them fails;
// the one after it has swept them, with no restart in between.
func killInsideRefTransaction(t *testing.T) {
	e := newEnv(t)
	pidFile := filepath.Join(t.TempDir(), "pids")
	e.git = e.runner(pidRecorder(t, pidFile))
	e.reopen()
	u := e.up.Create("reflock")
	c1 := u.Commit("main", "one")
	r := e.repo(1)
	e.sync(r, u)
	prev := e.live(r).Refs

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := e.git.Run(context.Background(), gitx.Cmd{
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
	if err := syscall.Kill(pidOf(t, pidFile, "update-ref"), syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil {
		t.Fatal("SIGKILLed update-ref reported success")
	}
	_ = stdinW.Close()
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("lock file did not survive the kill: %v", err)
	}

	// The first sync to need the ref fails on the stale lock...
	u.Commit("main", "two")
	e.clock.Advance(10 * time.Second)
	if _, err := r.Sync(context.Background(), u.URL(), e.creds); err == nil {
		t.Fatal("sync succeeded although refs/heads/main is locked")
	}
	e.assertNothingLost(r, prev)
	// ...and because it failed, the next one sweeps before it starts.
	e.sync(r, u)
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("stale lock survives: %v", err)
	}
	e.assertMirrors(r, u)
	e.assertNothingLost(r, prev)
}
