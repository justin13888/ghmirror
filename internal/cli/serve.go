//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/version"
)

// StateReadyCheck is the name of the readiness check `serve` registers
// itself: the state DB answers.
const StateReadyCheck = "state_db"

// closeTimeout bounds releasing the components after the services stopped:
// closing the state DB, releasing the lock, flushing traces.
const closeTimeout = 5 * time.Second

// Components is everything `serve` builds before any service runs, and the
// list of services it will run. wireServe (wire.go) receives it to add the
// services of the other packages.
type Components struct {
	Config  *config.Config
	Logger  *slog.Logger
	Metrics *obs.Metrics
	Tracing *obs.Tracing
	Clock   clock.Clock
	Layout  datadir.Layout
	// Lock is the held single-writer lock; nil when another process is the
	// writer and this one serves read-only (docs/spec.md section 6).
	Lock *datadir.Lock
	// State is opened read-only when Lock is nil.
	State *state.Store
	Git   *gitx.Runner
	// Mirrors is read-only when Lock is nil.
	Mirrors *mirror.Store
	// Readiness is what /readyz evaluates. Register a check for anything
	// that must work before the process can serve a request.
	Readiness *obs.Readiness
	// Ops is the ops server; it is already in the service list.
	Ops *obs.OpsServer

	services []Service
	closers  []closer
}

type closer struct {
	name string
	fn   func(context.Context) error
}

// Writer reports whether this process holds the single-writer lock, and so
// is the one that syncs, maintains and prunes.
func (c *Components) Writer() bool { return c.Lock != nil }

// Add appends a service that runs in every mode (the public HTTP server).
func (c *Components) Add(s Service) { c.services = append(c.services, s) }

// AddWriter appends a service only the single writer may run (the
// scheduler, the retention loop). In a read-only process it is not added,
// and that is logged. It reports whether the service was added.
func (c *Components) AddWriter(s Service) bool {
	if !c.Writer() {
		c.Logger.Info("read-only mode: service not started", "service", s.Name)
		return false
	}
	c.Add(s)
	return true
}

// Services lists the names of the services in start order.
func (c *Components) Services() []string {
	names := make([]string, len(c.services))
	for i, s := range c.services {
		names[i] = s.Name
	}
	return names
}

// OnClose registers a function to run after every service has stopped.
// Functions run in reverse order of registration, each with a context that
// carries the remaining close deadline.
func (c *Components) OnClose(name string, fn func(context.Context) error) {
	c.closers = append(c.closers, closer{name: name, fn: fn})
}

// Close releases the components in reverse order of construction. It keeps
// going after a failure and returns every error joined.
func (c *Components) Close(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	var errs []error
	for i := len(c.closers) - 1; i >= 0; i-- {
		if err := c.closers[i].fn(ctx); err != nil {
			errs = append(errs, fmt.Errorf("close %s: %w", c.closers[i].name, err))
		}
	}
	c.closers = nil
	return errors.Join(errs...)
}

// build constructs the components in dependency order. On failure it
// releases what it had built.
func (a *App) build(ctx context.Context, cfg *config.Config, log *slog.Logger) (_ *Components, err error) {
	c := &Components{Config: cfg, Logger: log, Clock: clock.System{}, Readiness: obs.NewReadiness()}
	defer func() {
		if err != nil {
			err = errors.Join(err, c.Close(ctx))
		}
	}()

	if c.Tracing, err = obs.SetupTracing(ctx, version.String()); err != nil {
		return nil, err
	}
	c.OnClose("tracing", c.Tracing.Shutdown)
	c.Metrics = obs.NewMetrics()
	if err := c.Metrics.Err(); err != nil {
		return nil, err
	}

	if c.Layout, err = datadir.Prepare(cfg.DataDir); err != nil {
		return nil, err
	}
	lock, err := c.Layout.Lock()
	switch {
	case errors.Is(err, datadir.ErrLocked):
		log.WarnContext(ctx, "another ghmirror process holds the writer lock: serving read-only; this process will not sync, maintain or prune",
			"lock", c.Layout.LockFile)
	case err != nil:
		return nil, err
	default:
		c.Lock = lock
		c.OnClose("writer lock", func(context.Context) error { return lock.Release() })
	}

	if c.Writer() {
		c.State, err = state.Open(ctx, c.Layout.StateDB)
	} else {
		c.State, err = state.OpenReadOnly(ctx, c.Layout.StateDB)
	}
	if err != nil {
		return nil, err
	}
	c.OnClose("state DB", func(context.Context) error { return c.State.Close() })
	c.Readiness.Register(StateReadyCheck, c.State.Ping)

	c.Git, err = gitx.New(gitx.Options{
		Home: c.Layout.Home, TmpDir: c.Layout.Tmp,
		Logger: log, Metrics: c.Metrics, Tracer: c.Tracing.Tracer(),
	})
	if err != nil {
		return nil, err
	}
	if err := c.Git.CheckVersion(ctx); err != nil {
		return nil, err
	}
	if c.Writer() {
		// No git child of an earlier process can be alive: the lock is ours.
		if err := c.Layout.CleanTmp(); err != nil {
			return nil, err
		}
	}
	c.Mirrors, err = mirror.NewStore(mirror.Options{
		Root: c.Layout.Repos, Git: c.Git, Lock: c.Lock,
		Clock: c.Clock, Logger: log, Metrics: c.Metrics,
	})
	if err != nil {
		return nil, err
	}
	if c.Writer() {
		c.startupRecovery(ctx)
	}

	c.Ops = obs.NewOpsServer(obs.OpsOptions{Addr: cfg.OpsAddr, Metrics: c.Metrics, Readiness: c.Readiness, Logger: log})
	c.Add(Service{Name: "ops server", Start: c.Ops.Listen, Run: c.Ops.Serve})
	return c, nil
}

// startupRecovery is the startup pass of docs/spec.md section 3. A repository that
// cannot be recovered is logged and left to its next sync: one damaged
// mirror must not keep every other one from being served.
func (c *Components) startupRecovery(ctx context.Context) {
	swept, err := c.Mirrors.SweepTmp()
	if err != nil {
		c.Logger.ErrorContext(ctx, "startup: sweep temporary repositories", "error", err.Error())
	}
	if err := c.Mirrors.RecoverAll(ctx); err != nil {
		c.Logger.ErrorContext(ctx, "startup: recovery left problems behind", "error", err.Error())
	}
	c.Logger.InfoContext(ctx, "startup recovery done", "swept_tmp_repos", swept)
}

// serve mirrors and serves until SIGINT or SIGTERM.
func (a *App) serve(ctx context.Context, args []string) error {
	if err := a.noArgs(a.flagSet("serve"), args); err != nil {
		return err
	}
	cfg, err := config.LoadScope(config.ScopeServe, a.environ, a.readFile)
	if err != nil {
		return err
	}
	log := obs.NewLogger(a.stderr, cfg.LogLevel)
	// From here on stderr is a JSON log stream: failures are log records.
	fail := func(msg string, err error) error {
		log.ErrorContext(ctx, msg, "error", err.Error())
		return errReported
	}
	log.InfoContext(ctx, "ghmirror starting", "version", version.String(), "data_dir", cfg.DataDir)

	c, err := a.build(ctx, cfg, log)
	if err != nil {
		return fail("startup failed", err)
	}
	if err := a.wireServe(ctx, c); err != nil {
		return fail("startup failed", errors.Join(err, c.Close(ctx)))
	}
	log.InfoContext(ctx, "starting services", "writer", c.Writer(), "services", c.Services(),
		"readiness_checks", c.Readiness.Names(), "tracing", c.Tracing.Enabled)

	runErr := runServices(ctx, log, c.services, a.shutdownTimeout)
	closeErr := c.Close(ctx)
	if err := errors.Join(runErr, closeErr); err != nil {
		return fail("ghmirror stopped with errors", err)
	}
	log.InfoContext(ctx, "ghmirror stopped")
	return nil
}
