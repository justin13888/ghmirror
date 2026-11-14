package obs

import (
	"context"
	"sync"
	"time"
)

// DefaultCheckTimeout bounds one readiness check, so a hung dependency
// answers the probe with a failure instead of hanging it.
const DefaultCheckTimeout = 5 * time.Second

// ReadyCheck reports nil when the thing it watches can serve.
type ReadyCheck func(ctx context.Context) error

// CheckResult is the outcome of one readiness check, as /readyz reports it.
type CheckResult struct {
	Name  string `json:"name"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// Readiness is the named set of checks /readyz evaluates. Checks say whether
// the process can serve a request right now; sync freshness is deliberately
// not one (docs/spec.md section 8): a mirror that is behind still serves.
// The zero value is usable and is ready.
type Readiness struct {
	// Timeout bounds each check; DefaultCheckTimeout when zero.
	Timeout time.Duration

	mu     sync.Mutex
	checks []*namedCheck
}

type namedCheck struct {
	name  string
	check ReadyCheck
	// run is the evaluation in flight, if any. At most one runs per check:
	// probes arrive every few seconds for the life of the process, and a
	// check that hangs must cost one goroutine, not one per probe.
	run *checkRun
}

// checkRun is one evaluation of a check, shared by every probe that arrives
// while it is in flight.
type checkRun struct {
	done chan struct{}
	err  error // valid once done is closed
}

// NewReadiness returns an empty set.
func NewReadiness() *Readiness { return &Readiness{} }

// Register adds a check, or replaces the one with the same name (keeping its
// position). It may be called while the ops server is running.
func (r *Readiness) Register(name string, check ReadyCheck) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.checks {
		if r.checks[i].name == name {
			// A fresh entry: an evaluation of the old check still in
			// flight says nothing about the new one.
			r.checks[i] = &namedCheck{name: name, check: check}
			return
		}
	}
	r.checks = append(r.checks, &namedCheck{name: name, check: check})
}

// Names lists the registered checks in registration order.
func (r *Readiness) Names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, len(r.checks))
	for i, c := range r.checks {
		names[i] = c.name
	}
	return names
}

// join returns the evaluation of c in flight, starting one if there is none.
func (r *Readiness) join(ctx context.Context, c *namedCheck, timeout time.Duration) *checkRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.run != nil {
		return c.run
	}
	run := &checkRun{done: make(chan struct{})}
	c.run = run
	// The evaluation belongs to no single probe: it outlives the request
	// that started it and is bounded by the timeout alone.
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	go func() {
		defer cancel()
		run.err = c.check(runCtx)
		r.mu.Lock()
		c.run = nil
		r.mu.Unlock()
		close(run.done)
	}()
	return run
}

// Check evaluates every check, concurrently, and reports the results in
// registration order and whether all of them passed. A probe that arrives
// while a check is still being evaluated for an earlier probe waits for that
// evaluation instead of starting another; either way it waits at most the
// timeout, and reports the check as failed when it has no answer by then.
func (r *Readiness) Check(ctx context.Context) ([]CheckResult, bool) {
	r.mu.Lock()
	checks := make([]*namedCheck, len(r.checks))
	copy(checks, r.checks)
	r.mu.Unlock()

	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultCheckTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	results := make([]CheckResult, len(checks))
	runs := make([]*checkRun, len(checks))
	for i, c := range checks {
		results[i].Name = c.name
		runs[i] = r.join(ctx, c, timeout)
	}
	ready := true
	for i, run := range runs {
		var err error
		select {
		case <-run.done:
			err = run.err
		case <-ctx.Done():
			// An answer that is already there counts, even if another
			// check used up the time.
			select {
			case <-run.done:
				err = run.err
			default:
				err = ctx.Err()
			}
		}
		if err != nil {
			results[i].Error = err.Error()
			ready = false
			continue
		}
		results[i].OK = true
	}
	return results, ready
}
