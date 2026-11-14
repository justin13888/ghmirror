//go:build unix

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/state"
)

// Durations the tests give the lock timing, each distinct so afterFunc can
// tell the timers apart. None of them ever elapses for real.
const (
	testLockWait  = 61 * time.Second
	testLockPoll  = 7 * time.Second
	testLockRetry = 31 * time.Second
)

// heldDataDir is a data directory whose writer lock the test holds, as
// another ghmirror process would, with a state DB when withState is set.
func heldDataDir(t *testing.T, withState bool) (string, datadir.Layout, *datadir.Lock) {
	t.Helper()
	dir := t.TempDir()
	layout, err := datadir.Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := layout.Lock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if lock.Held() {
			_ = lock.Release()
		}
	})
	if withState {
		writer, err := state.Open(context.Background(), layout.StateDB)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = writer.Close() })
	}
	return dir, layout, lock
}

// lockTimers wires the three lock timers of an App to channels the test
// controls.
type lockTimers struct {
	giveUp, poll, retry chan time.Time
	// armed gets a value each time serve arms the poll or the retry timer:
	// it has finished the previous attempt at the lock and waits again.
	armed chan struct{}
}

func (l *lockTimers) install(a *App) {
	l.giveUp, l.poll, l.retry = make(chan time.Time), make(chan time.Time), make(chan time.Time)
	l.armed = make(chan struct{}, 64)
	a.lockWait, a.lockPoll, a.lockRetry = testLockWait, testLockPoll, testLockRetry
	timers := afterFunc(map[time.Duration]<-chan time.Time{testLockWait: l.giveUp, testLockPoll: l.poll, testLockRetry: l.retry})
	a.after = func(d time.Duration) <-chan time.Time {
		if d == testLockPoll || d == testLockRetry {
			l.armed <- struct{}{}
		}
		return timers(d)
	}
}

// tick waits until serve has armed its poll or retry timer, which means its
// previous attempt at the lock is over, and then lets that timer fire.
func (l *lockTimers) tick(t *testing.T, s *serving, timer chan time.Time) {
	t.Helper()
	l.settled(t, s)
	fire(t, s, timer)
}

// settled waits for serve to be waiting on its poll or retry timer again.
func (l *lockTimers) settled(t *testing.T, s *serving) {
	t.Helper()
	select {
	case <-l.armed:
	case code := <-s.exit:
		t.Fatalf("serve exited with %d instead of trying the lock again:\n%s", code, s.stderr.String())
	case <-time.After(waitTimeout):
		t.Fatalf("serve does not try the lock again:\n%s", s.stderr.String())
	}
}

// fire delivers one tick, failing if serve is not waiting on that timer.
func fire(t *testing.T, s *serving, timer chan time.Time) {
	t.Helper()
	select {
	case timer <- time.Now():
	case code := <-s.exit:
		t.Fatalf("serve exited with %d instead of waiting:\n%s", code, s.stderr.String())
	case <-time.After(waitTimeout):
		t.Fatalf("serve is not waiting on the timer:\n%s", s.stderr.String())
	}
}

// With the lock held elsewhere serve waits for it; when the wait runs out
// it serves read-only and runs no writer service (docs/spec.md section 6).
func TestServeReadOnlyWhenTheLockIsHeld(t *testing.T) {
	dir, layout, lock := heldDataDir(t, true)
	staleTmp := filepath.Join(layout.Tmp, "in-use-by-the-writer")
	if err := os.WriteFile(staleTmp, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	ev := newEvents()
	sched, web := newFake(ev, "scheduler"), newFake(ev, "http server")
	var timers lockTimers
	s := startServe(t, serveEnviron(dir), func(_ context.Context, c *Components) error {
		if c.AddWriter(sched.service()) {
			return errors.New("a read-only process was given a writer service")
		}
		c.Add(web.service())
		return nil
	}, timers.install)

	// While it waits for the lock it is alive and not ready.
	base := s.opsURL()
	s.stderr.waitFor(t, "waiting for it")
	if code, _ := get(t, base+"/healthz"); code != 200 {
		t.Errorf("healthz while waiting for the lock = %d", code)
	}
	if code, body := get(t, base+"/readyz"); code != 503 || !strings.Contains(body, `"name":"startup","ok":false`) {
		t.Errorf("readyz while waiting for the lock = %d %s", code, body)
	}
	timers.tick(t, s, timers.poll) // still held: keeps waiting
	timers.tick(t, s, timers.poll)
	timers.settled(t, s)
	fire(t, s, timers.giveUp) // the 60 seconds are over

	c := s.components()
	<-web.running
	s.stderr.waitFor(t, `"msg":"all services started"`)
	if c.Writer() || c.Lock != nil || !c.State.ReadOnly() || !c.Mirrors.ReadOnly() {
		t.Fatalf("read-only components: writer=%v state ro=%v mirrors ro=%v", c.Writer(), c.State.ReadOnly(), c.Mirrors.ReadOnly())
	}
	if got, want := c.Services(), []string{"ops server", lockWatchService, "http server"}; !slices.Equal(got, want) {
		t.Fatalf("services = %v, want %v", got, want)
	}
	if code, body := get(t, base+"/readyz"); code != 200 {
		t.Errorf("readyz of a read-only process = %d %s", code, body)
	}
	if code, body := get(t, base+"/metrics"); code != 200 || !strings.Contains(body, "\nghmirror_writer 0\n") {
		t.Errorf("metrics of a read-only process lack ghmirror_writer 0 (%d)", code)
	}
	// The writer's temporary files are not this process's to remove.
	if _, err := os.Stat(staleTmp); err != nil {
		t.Errorf("a read-only process cleaned the writer's TMPDIR: %v", err)
	}
	// The lock is probed again and again; while it is held nothing changes.
	timers.tick(t, s, timers.retry)
	timers.tick(t, s, timers.retry)
	timers.settled(t, s)

	s.cancel()
	if code := s.wait(); code != ExitOK {
		t.Fatalf("exit code = %d\n%s", code, s.stderr.String())
	}
	if got, want := ev.String(), "start http server, stop http server"; got != want {
		t.Fatalf("service events: %s", got)
	}
	if !lock.Held() || lockFree(t, dir) {
		t.Fatal("the read-only process released the writer's lock")
	}
	recs := logRecords(t, s.stderr.String())
	if !hasLog(recs, "WARN", "serving read-only") || !hasLog(recs, "INFO", "read-only mode: service not started") {
		t.Errorf("read-only mode is not logged clearly:\n%s", s.stderr.String())
	}
}

// The lock becomes free during the startup wait (the previous process of a
// restart finished its shutdown): serve becomes the writer.
func TestServeWaitsForTheLockAndBecomesWriter(t *testing.T) {
	dir, _, lock := heldDataDir(t, false)
	var timers lockTimers
	s := startServe(t, serveEnviron(dir), nil, timers.install)
	s.stderr.waitFor(t, "waiting for it")
	timers.tick(t, s, timers.poll) // still held: it keeps waiting
	timers.settled(t, s)
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	fire(t, s, timers.poll)
	c := s.components()
	s.stderr.waitFor(t, `"msg":"all services started"`)
	if !c.Writer() || c.State.ReadOnly() || c.Mirrors.ReadOnly() {
		t.Fatalf("after the lock was released: writer=%v", c.Writer())
	}
	if got, want := c.Services(), []string{"ops server"}; !slices.Equal(got, want) {
		t.Fatalf("services = %v, want %v", got, want)
	}
	s.cancel()
	if code := s.wait(); code != ExitOK || hasLog(logRecords(t, s.stderr.String()), "WARN", "") {
		t.Fatalf("exit code = %d\n%s", code, s.stderr.String())
	}
}

// A signal during the wait for the lock ends the wait: exit 0, promptly.
func TestServeInterruptedWhileWaitingForTheLock(t *testing.T) {
	dir, _, _ := heldDataDir(t, true)
	var timers lockTimers
	s := startServe(t, serveEnviron(dir), nil, timers.install)
	s.stderr.waitFor(t, "waiting for it")
	s.cancel()
	if code := s.wait(); code != ExitOK {
		t.Fatalf("exit code = %d\n%s", code, s.stderr.String())
	}
	recs := logRecords(t, s.stderr.String())
	if !hasLog(recs, "INFO", "startup interrupted by the shutdown request") || hasLog(recs, "ERROR", "") {
		t.Errorf("logs:\n%s", s.stderr.String())
	}
}

// A read-only process notices that the writer is gone and exits non-zero,
// so that its supervisor starts it again, this time as the writer.
func TestServeReadOnlyExitsWhenTheLockBecomesFree(t *testing.T) {
	dir, _, lock := heldDataDir(t, true)
	var timers lockTimers
	s := startServe(t, serveEnviron(dir), nil, func(a *App) {
		timers.install(a)
		a.lockWait = 0 // no startup wait: read-only at once
	})
	c := s.components()
	s.stderr.waitFor(t, `"msg":"all services started"`)
	if c.Writer() {
		t.Fatal("writer although the lock is held")
	}
	timers.tick(t, s, timers.retry) // held: nothing happens
	timers.settled(t, s)
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	fire(t, s, timers.retry)
	if code := s.wait(); code != ExitFailure {
		t.Fatalf("exit code = %d, want %d\n%s", code, ExitFailure, s.stderr.String())
	}
	recs := logRecords(t, s.stderr.String())
	if !hasLog(recs, "ERROR", "the writer lock is free: no process is mirroring") {
		t.Errorf("the reason is not logged:\n%s", s.stderr.String())
	}
	// It did not keep the lock it probed, and never promoted itself.
	if !lockFree(t, dir) || c.Writer() || !c.State.ReadOnly() {
		t.Fatal("the read-only process kept the lock or promoted itself")
	}
}

// Before the writer has created the state DB there is nothing to serve.
func TestServeReadOnlyWithoutAStateDB(t *testing.T) {
	dir, _, _ := heldDataDir(t, false)
	s := startServe(t, serveEnviron(dir), nil, func(a *App) { a.lockWait = 0 })
	if code := s.wait(); code != ExitFailure {
		t.Fatalf("exit code = %d\n%s", code, s.stderr.String())
	}
	found := false
	for _, rec := range logRecords(t, s.stderr.String()) {
		text, _ := rec["error"].(string)
		found = found || (rec["level"] == "ERROR" && strings.Contains(text, "startup: state: open read-only"))
	}
	if !found {
		t.Errorf("the failure is not logged:\n%s", s.stderr.String())
	}
}
