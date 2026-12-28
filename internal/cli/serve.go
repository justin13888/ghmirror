//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/version"
)

// Names of the readiness checks `serve` registers itself.
const (
	// StartupReadyCheck fails until every service has started: the ops
	// port answers /healthz from the first moment, and /readyz says 503
	// while the lock is awaited and recovery runs.
	StartupReadyCheck = "startup"
	// StateReadyCheck: the state DB answers.
	StateReadyCheck = "state_db"
)

const (
	// closeTimeout bounds each function registered with OnClose.
	closeTimeout = 3 * time.Second
	// defaultTraceTimeout bounds the final trace flush. A collector that is
	// slow or gone costs this long at shutdown and nothing else.
	defaultTraceTimeout = 2 * time.Second
)

// Components is everything `serve` builds before the services of the other
// packages start, and the list of services it runs. wireServe (wire.go)
// receives it to add those services.
type Components struct {
	Config  *config.Config
	Logger  *slog.Logger
	Metrics *obs.Metrics
	Tracing *obs.Tracing
	Clock   clock.Clock
	Layout  datadir.Layout
	// Lock is the held single-writer lock; nil when another process is the
	// writer and this one serves read-only (docs/spec/06-state.md).
	Lock *datadir.Lock
	// State is opened read-only when Lock is nil.
	State *state.Store
	Git   *gitx.Runner
	// Mirrors is read-only when Lock is nil.
	Mirrors *mirror.Store
	// LFS is where LFS objects are; nil when LFS is off.
	LFS lfs.Storage
	// Readiness is what /readyz evaluates. Register a check for anything
	// that must work before the process can serve a request.
	Readiness *obs.Readiness
	// Ops is the ops server. It is the first service and is already
	// running when wireServe is called.
	Ops *obs.OpsServer

	services     []Service
	closers      []closer
	started      atomic.Bool
	traceTimeout time.Duration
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

// OnClose registers a function to run after every service has stopped,
// before the state DB is closed and the writer lock released. Functions run
// in reverse order of registration, each with a live context that carries a
// short deadline. They do not run when a service failed to stop.
func (c *Components) OnClose(name string, fn func(context.Context) error) {
	c.closers = append(c.closers, closer{name: name, fn: fn})
}

// Close releases the components once every service has stopped: the OnClose
// functions, the trace flush, the state DB and, last, the writer lock. It
// works with a context that is already cancelled (it always is, after a
// signal), keeps going after a failure and returns every error joined. A
// failed trace flush is a warning, never an error.
func (c *Components) Close(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	var errs []error
	for i := len(c.closers) - 1; i >= 0; i-- {
		cctx, cancel := context.WithTimeout(ctx, closeTimeout)
		if err := c.closers[i].fn(cctx); err != nil {
			errs = append(errs, fmt.Errorf("close %s: %w", c.closers[i].name, err))
		}
		cancel()
	}
	c.closers = nil
	c.flushTraces(ctx)
	if c.State != nil {
		if err := c.State.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if c.Lock != nil {
		if err := c.Lock.Release(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// abandon is Close for a shutdown that left a service running. That service
// may still be writing: releasing the lock would let another process become
// the writer and run recovery, which deletes the lock files of the git
// children this one still has. So nothing is released; the lock goes with
// the process, when everything in it is gone.
func (c *Components) abandon(ctx context.Context) {
	c.Logger.ErrorContext(ctx, "a service is still running: keeping the writer lock and the state DB open until the process exits",
		"writer", c.Writer())
	c.flushTraces(context.WithoutCancel(ctx))
}

func (c *Components) flushTraces(ctx context.Context) {
	if c.Tracing == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, c.traceTimeout)
	defer cancel()
	if err := c.Tracing.Shutdown(ctx); err != nil {
		c.Logger.WarnContext(ctx, "trace flush failed: the last spans may be lost", "error", err.Error())
	}
}

// startupCheck is the StartupReadyCheck.
func (c *Components) startupCheck(context.Context) error {
	if !c.started.Load() {
		return errors.New("starting")
	}
	return nil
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
	failed := false
	fail := func(msg string, err error) {
		log.ErrorContext(ctx, msg, "error", err.Error())
		failed = true
	}
	log.InfoContext(ctx, "ghmirror starting", "version", version.String(), "data_dir", cfg.DataDir)

	c := &Components{
		Config: cfg, Logger: log, Clock: clock.System{}, Readiness: obs.NewReadiness(),
		Metrics: obs.NewMetrics(), traceTimeout: a.traceTimeout,
	}
	// ...and so is whatever a library would print there by itself.
	obs.CaptureLibraryLogs(log, c.Clock.Now)
	c.Readiness.Register(StartupReadyCheck, c.startupCheck)
	if err := c.Metrics.Err(); err != nil {
		fail("startup failed", err)
		return errReported
	}
	if c.Tracing, err = a.setupTracing(ctx, version.String()); err != nil {
		fail("startup failed", err)
		return errReported
	}
	c.Ops = obs.NewOpsServer(obs.OpsOptions{Addr: cfg.OpsAddr, Metrics: c.Metrics, Readiness: c.Readiness, Logger: log})
	c.Add(Service{Name: "ops server", Start: c.Ops.Listen, Run: c.Ops.Serve})

	// The ops server comes up first, so /healthz answers while the lock is
	// awaited and recovery runs; everything else starts behind it.
	// The supervisor holds the signal context and hands every Start the
	// startup context derived from it.
	sup := newSupervisor(ctx, log, a.shutdownTimeout, a.after)
	if sup.Start(c.services[0]) { //nolint:contextcheck // see above
		switch err := a.startup(sup, c); { //nolint:contextcheck // see above
		case err == nil:
		case ctx.Err() != nil:
			log.InfoContext(ctx, "startup interrupted by the shutdown request", "error", err.Error())
		default:
			sup.Abort(fmt.Errorf("startup: %w", err))
		}
	}
	if sup.Ready() {
		c.started.Store(true)
		log.InfoContext(ctx, "all services started", "services", c.Services(), "writer", c.Writer())
	}

	runErr := sup.Wait()
	if errors.Is(runErr, errStillRunning) {
		c.abandon(ctx)
	} else if err := c.Close(ctx); err != nil {
		runErr = errors.Join(runErr, err)
	}
	if runErr != nil {
		fail("ghmirror stopped with errors", runErr)
	}
	if failed {
		return errReported
	}
	log.InfoContext(ctx, "ghmirror stopped")
	return nil
}

// startup opens the storage, lets wireServe add its services and starts
// them. Its context ends with the first signal or the first service to die.
func (a *App) startup(sup *supervisor, c *Components) error {
	ctx := sup.StartContext()
	if err := a.openStorage(ctx, c); err != nil {
		return err
	}
	if err := a.wireServe(ctx, c); err != nil {
		return err
	}
	c.Logger.InfoContext(ctx, "starting services", "writer", c.Writer(), "services", c.Services(),
		"readiness_checks", c.Readiness.Names(), "tracing", c.Tracing.Enabled)
	for _, svc := range c.services[1:] {
		if !sup.Start(svc) {
			break
		}
	}
	return nil
}
