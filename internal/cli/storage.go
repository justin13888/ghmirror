//go:build unix

package cli

import (
	"context"
	"errors"
	"time"

	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// defaultLockWait is how long `serve` waits at startup for the writer
	// lock before it settles for read-only mode: long enough for the
	// previous process of a restart or a rollout to finish its shutdown.
	defaultLockWait = 60 * time.Second
	// defaultLockPoll is how often it tries during that wait.
	defaultLockPoll = time.Second
	// defaultLockRetry is how often a read-only process checks whether the
	// lock has become free.
	defaultLockRetry = 30 * time.Second
)

// lockWatchService is the name of the service a read-only process runs to
// notice that the writer is gone.
const lockWatchService = "writer lock watch"

// errWriterLockFree stops a read-only process: the lock it could not get is
// free now, and the way to become the writer is to start again.
var errWriterLockFree = errors.New("the writer lock is free: exiting so that the supervisor restarts this process as the writer")

// openStorage builds everything that lives in the data directory, in
// dependency order: the layout, the writer lock (or read-only mode), the
// state DB, git, the mirror store, and, in the writer, startup recovery.
// What it opened is released by Components.Close, also after a failure.
func (a *App) openStorage(ctx context.Context, c *Components) (err error) {
	log := c.Logger
	if c.Layout, err = datadir.Prepare(c.Config.DataDir); err != nil {
		return err
	}
	if c.Lock, err = a.acquireLock(ctx, c); err != nil {
		return err
	}
	if c.Writer() {
		c.Metrics.Writer.Set(1)
		c.State, err = state.Open(ctx, c.Layout.StateDB)
	} else {
		c.Metrics.Writer.Set(0)
		log.WarnContext(ctx, "another ghmirror process holds the writer lock: serving read-only; this process will not sync, maintain or prune, and exits when the lock becomes free",
			"lock", c.Layout.LockFile, "waited", a.lockWait.String(), "retry_every", a.lockRetry.String())
		c.Add(Service{Name: lockWatchService, Run: func(ctx context.Context) error { return a.watchLock(ctx, c) }})
		c.State, err = state.OpenReadOnly(ctx, c.Layout.StateDB)
	}
	if err != nil {
		return err
	}
	c.Readiness.Register(StateReadyCheck, c.State.Ping)

	c.Git, err = gitx.New(gitx.Options{
		Home: c.Layout.Home, TmpDir: c.Layout.Tmp,
		Logger: log, Metrics: c.Metrics, Tracer: c.Tracing.Tracer(),
	})
	if err != nil {
		return err
	}
	if err := c.Git.CheckVersion(ctx); err != nil {
		return err
	}
	if c.Writer() {
		// No git child of an earlier process can be alive: the lock is ours.
		if err := c.Layout.CleanTmp(); err != nil {
			return err
		}
	}
	c.Mirrors, err = mirror.NewStore(mirror.Options{
		Root: c.Layout.Repos, Git: c.Git, Lock: c.Lock,
		Clock: c.Clock, Logger: log, Metrics: c.Metrics,
	})
	if err != nil {
		return err
	}
	if !c.Writer() {
		return nil
	}

	// The startup pass of docs/spec.md section 3. A repository that cannot
	// be recovered is logged and left to its next sync: one damaged mirror
	// must not keep every other one from being served.
	if a.beforeRecovery != nil {
		a.beforeRecovery(c)
	}
	err = c.Mirrors.RecoverAll(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		log.ErrorContext(ctx, "startup: recovery left problems behind", "error", err.Error())
	}
	log.InfoContext(ctx, "startup recovery done")
	return nil
}

// acquireLock takes the writer lock, waiting up to lockWait when another
// process has it. It returns nil without an error for read-only mode.
func (a *App) acquireLock(ctx context.Context, c *Components) (*datadir.Lock, error) {
	lock, err := c.Layout.Lock()
	if !errors.Is(err, datadir.ErrLocked) {
		return lock, err
	}
	if a.lockWait <= 0 {
		return nil, nil
	}
	c.Logger.InfoContext(ctx, "another ghmirror process holds the writer lock: waiting for it",
		"lock", c.Layout.LockFile, "up_to", a.lockWait.String())
	giveUp := a.after(a.lockWait)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-giveUp:
			return nil, nil
		case <-a.after(a.lockPoll):
		}
		lock, err := c.Layout.Lock()
		if !errors.Is(err, datadir.ErrLocked) {
			return lock, err
		}
	}
}

// watchLock runs in a read-only process. When the lock can be taken, the
// writer is gone and nothing is being mirrored: it lets go of the lock again
// and fails, which stops the process with a non-zero exit code. Promotion in
// place is deliberately not attempted; a restart builds a writer the one
// tested way.
func (a *App) watchLock(ctx context.Context, c *Components) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-a.after(a.lockRetry):
		}
		lock, err := c.Layout.Lock()
		switch {
		case errors.Is(err, datadir.ErrLocked):
			continue
		case err != nil:
			c.Logger.WarnContext(ctx, "read-only mode: cannot probe the writer lock", "error", err.Error())
			continue
		}
		if err := lock.Release(); err != nil {
			return err
		}
		c.Logger.ErrorContext(ctx, "the writer lock is free: no process is mirroring; exiting so that the supervisor restarts this one as the writer",
			"lock", c.Layout.LockFile)
		return errWriterLockFree
	}
}
