//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// defaultShutdownTimeout bounds the graceful shutdown of the services of
// `serve`. With the time closing the components may take it stays under
// the 30s Kubernetes waits before SIGKILL by default.
const defaultShutdownTimeout = 20 * time.Second

// errStillRunning marks a shutdown that gave up on a service: whatever that
// service uses (the writer lock above all) must not be released.
var errStillRunning = errors.New("services are still running")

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
	// readiness) can count on it. Its context is cancelled by the first
	// SIGINT or SIGTERM and when an already running service dies, so a
	// slow start can be abandoned. A failure aborts the startup. Run is
	// called exactly when Start succeeded, so Run owns releasing whatever
	// Start acquired.
	Start func(ctx context.Context) error
	// Run blocks until ctx is cancelled, then finishes in-flight work and
	// returns nil (or the context's error). Its context is not the signal
	// context: it is cancelled when it is this service's turn to stop.
	Run func(ctx context.Context) error
}

type runningService struct {
	Service
	cancel context.CancelFunc
	done   chan struct{} // closed when Run has returned
	err    error         // valid once done is closed
	failed bool          // already counted as the reason to stop
}

// supervisor starts services one by one, waits for a signal or for the
// first service to stop, and shuts everything down in reverse order.
type supervisor struct {
	ctx   context.Context // cancelled by the first signal
	log   *slog.Logger
	grace time.Duration
	// after is time.After, injected so tests decide when the grace ends.
	after func(time.Duration) <-chan time.Time

	startCtx    context.Context
	cancelStart context.CancelFunc
	running     []*runningService
	// firstExit receives the first service whose Run returned.
	firstExit chan *runningService
	cause     error
}

func newSupervisor(ctx context.Context, log *slog.Logger, grace time.Duration, after func(time.Duration) <-chan time.Time) *supervisor {
	if after == nil {
		after = time.After
	}
	s := &supervisor{ctx: ctx, log: log, grace: grace, after: after, firstExit: make(chan *runningService, 1)}
	s.startCtx, s.cancelStart = context.WithCancel(ctx)
	return s
}

// StartContext is the context of everything that happens during startup: it
// is cancelled by the first signal and by the first service that stops.
func (s *supervisor) StartContext() context.Context { return s.startCtx }

// takeExit records a service that stopped by itself as the reason to stop.
func (s *supervisor) takeExit() bool {
	select {
	case r := <-s.firstExit:
		s.fail(r)
		return true
	default:
		return false
	}
}

func (s *supervisor) fail(r *runningService) {
	r.failed = true
	err := fmt.Errorf("%s stopped unexpectedly", r.Name)
	if r.err != nil {
		err = fmt.Errorf("%s: %w", r.Name, r.err)
	}
	if s.cause == nil {
		s.cause = err
	}
}

// Start starts one service. It reports false when the startup is over (a
// signal arrived, this service did not start, or a running one stopped) and
// no further service should be started; Wait then does the rest.
func (s *supervisor) Start(svc Service) bool {
	if s.cause != nil || s.takeExit() || s.ctx.Err() != nil {
		return false
	}
	if svc.Run == nil {
		s.cause = fmt.Errorf("start %s: the service has no Run function", svc.Name)
		return false
	}
	if svc.Start != nil {
		if err := svc.Start(s.startCtx); err != nil {
			switch {
			case s.takeExit(): // the start was cut short by a dying service
			case s.ctx.Err() != nil:
				s.log.InfoContext(s.ctx, "startup interrupted", "service", svc.Name)
			default:
				s.cause = fmt.Errorf("start %s: %w", svc.Name, err)
			}
			return false
		}
	}
	// Each service has its own context, cancelled in shutdown order rather
	// than all at once by the signal.
	sctx, cancel := context.WithCancel(context.WithoutCancel(s.ctx))
	r := &runningService{Service: svc, cancel: cancel, done: make(chan struct{})}
	go func() {
		r.err = r.Run(sctx)
		close(r.done)
		select {
		case s.firstExit <- r:
		default:
		}
		s.cancelStart()
	}()
	s.running = append(s.running, r)
	s.log.InfoContext(s.ctx, "service started", "service", svc.Name)
	return !s.takeExit() && s.ctx.Err() == nil
}

// Abort ends the startup with a failure from outside the services (a
// component could not be built). A service that died meanwhile is the more
// likely root cause and wins.
func (s *supervisor) Abort(err error) {
	if !s.takeExit() && s.cause == nil {
		s.cause = err
	}
}

// Ready reports whether every Start so far succeeded and nothing has asked
// the process to stop.
func (s *supervisor) Ready() bool {
	return s.cause == nil && !s.takeExit() && s.ctx.Err() == nil
}

// Wait blocks until a signal arrives or a service stops, then stops the
// services in reverse order within the grace period. It returns nil only for
// a clean, requested shutdown; the error wraps errStillRunning when a
// service did not stop in time.
func (s *supervisor) Wait() error {
	defer s.cancelStart()
	if s.cause == nil {
		select {
		case <-s.ctx.Done():
			s.log.InfoContext(s.ctx, "shutdown requested", "grace", s.grace.String())
		case r := <-s.firstExit:
			s.fail(r)
		}
	}
	if s.cause != nil {
		s.log.ErrorContext(s.ctx, "stopping after a failure", "error", s.cause.Error())
	}

	deadline := s.after(s.grace)
	for i := len(s.running) - 1; i >= 0; i-- {
		r := s.running[i]
		r.cancel()
		select {
		case <-r.done:
		case <-deadline:
			// Out of time: the services still running are cancelled
			// without waiting, and the process exits with them running.
			for _, rest := range s.running[:i] {
				rest.cancel()
			}
			s.log.ErrorContext(s.ctx, "shutdown deadline exceeded", "service", r.Name, "grace", s.grace.String())
			return errors.Join(s.cause, fmt.Errorf("%s did not stop within %s: %w", r.Name, s.grace, errStillRunning))
		}
		switch {
		case r.failed:
		case r.err != nil && !errors.Is(r.err, context.Canceled):
			s.log.ErrorContext(s.ctx, "service stopped with an error", "service", r.Name, "error", r.err.Error())
			s.cause = errors.Join(s.cause, fmt.Errorf("%s: %w", r.Name, r.err))
		default:
			s.log.InfoContext(s.ctx, "service stopped", "service", r.Name)
		}
	}
	return s.cause
}
