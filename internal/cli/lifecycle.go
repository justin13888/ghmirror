//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// defaultShutdownTimeout bounds the graceful shutdown of `serve`, start to
// end. With closeTimeout it stays under the 30s Kubernetes waits before SIGKILL by
// default, so the process still gets to release the lock and flush traces.
const defaultShutdownTimeout = 20 * time.Second

// Service is one long-running part of `serve`: the ops server, the
// scheduler, the retention loop, the public HTTP server.
//
// Services start in the order they were added and stop in reverse order,
// each one only after the ones added later have stopped. A service that
// stops for any reason other than its context being cancelled, even with a
// nil error, is a failure: it stops every other service and the process
// exits non-zero.
type Service struct {
	// Name appears in logs and errors.
	Name string
	// Start, when set, runs synchronously before the next service starts:
	// the place to bind a listener, so that a later service (and
	// readiness) can count on it. A failure aborts the startup. Run is
	// called exactly when Start succeeded, so Run owns releasing whatever
	// Start acquired.
	Start func(ctx context.Context) error
	// Run blocks until ctx is cancelled, then finishes in-flight work and
	// returns nil (or the context's error).
	Run func(ctx context.Context) error
}

type runningService struct {
	Service
	cancel context.CancelFunc
	done   chan struct{} // closed when Run has returned
	err    error         // valid once done is closed
	failed bool          // already counted as the reason to stop
}

// runServices starts the services, waits for ctx to be cancelled (a signal)
// or for the first service to stop, shuts everything down in reverse order
// within grace, and returns nil only for a clean, requested shutdown.
func runServices(ctx context.Context, log *slog.Logger, services []Service, grace time.Duration) error {
	var (
		running []*runningService
		exits   = make(chan *runningService, len(services))
		cause   error
	)
	for _, svc := range services {
		if ctx.Err() != nil {
			break // asked to stop while still starting
		}
		// Each service has its own context, cancelled in shutdown order
		// rather than all at once by the signal.
		if svc.Run == nil {
			cause = fmt.Errorf("start %s: the service has no Run function", svc.Name)
			break
		}
		sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		if svc.Start != nil {
			if err := svc.Start(sctx); err != nil {
				cancel()
				cause = fmt.Errorf("start %s: %w", svc.Name, err)
				break
			}
		}
		r := &runningService{Service: svc, cancel: cancel, done: make(chan struct{})}
		go func() {
			r.err = r.Run(sctx)
			close(r.done)
			exits <- r
		}()
		running = append(running, r)
		log.InfoContext(ctx, "service started", "service", svc.Name)
	}

	if cause == nil {
		if ctx.Err() == nil {
			log.InfoContext(ctx, "all services started", "count", len(running))
		}
		select {
		case <-ctx.Done():
			log.InfoContext(ctx, "shutdown requested", "grace", grace.String())
		case r := <-exits:
			r.failed = true
			if r.err != nil {
				cause = fmt.Errorf("%s: %w", r.Name, r.err)
			} else {
				cause = fmt.Errorf("%s stopped unexpectedly", r.Name)
			}
		}
	}
	if cause != nil {
		log.ErrorContext(ctx, "stopping because a service failed", "error", cause.Error())
	}

	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	for i := len(running) - 1; i >= 0; i-- {
		r := running[i]
		r.cancel()
		select {
		case <-r.done:
		case <-deadline.C:
			// Out of time: the services still running are cancelled
			// without waiting, and the process exits with them running.
			for _, rest := range running[:i] {
				rest.cancel()
			}
			log.ErrorContext(ctx, "shutdown deadline exceeded", "service", r.Name, "grace", grace.String())
			return errors.Join(cause, fmt.Errorf("%s did not stop within %s", r.Name, grace))
		}
		switch {
		case r.failed:
		case r.err != nil && !errors.Is(r.err, context.Canceled):
			log.ErrorContext(ctx, "service stopped with an error", "service", r.Name, "error", r.err.Error())
			cause = errors.Join(cause, fmt.Errorf("%s: %w", r.Name, r.err))
		default:
			log.InfoContext(ctx, "service stopped", "service", r.Name)
		}
	}
	return cause
}
