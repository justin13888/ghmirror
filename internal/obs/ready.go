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

	mu     sync.RWMutex
	checks []namedCheck
}

type namedCheck struct {
	name  string
	check ReadyCheck
}

// NewReadiness returns an empty set.
func NewReadiness() *Readiness { return &Readiness{} }

// Register adds a check, or replaces the one with the same name. It may be
// called while the ops server is running.
func (r *Readiness) Register(name string, check ReadyCheck) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.checks {
		if r.checks[i].name == name {
			r.checks[i].check = check
			return
		}
	}
	r.checks = append(r.checks, namedCheck{name: name, check: check})
}

// Names lists the registered checks in registration order.
func (r *Readiness) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, len(r.checks))
	for i, c := range r.checks {
		names[i] = c.name
	}
	return names
}

// Check runs every check, concurrently, and reports the results in
// registration order and whether all of them passed.
func (r *Readiness) Check(ctx context.Context) ([]CheckResult, bool) {
	r.mu.RLock()
	checks := make([]namedCheck, len(r.checks))
	copy(checks, r.checks)
	r.mu.RUnlock()

	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultCheckTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	results := make([]CheckResult, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		results[i].Name = c.name
		wg.Go(func() {
			done := make(chan error, 1)
			go func() { done <- c.check(ctx) }()
			var err error
			select {
			case err = <-done:
			case <-ctx.Done():
				// A check that ignores its context must not hold the
				// probe: report the deadline and let it finish alone.
				err = ctx.Err()
			}
			if err != nil {
				results[i].Error = err.Error()
				return
			}
			results[i].OK = true
		})
	}
	wg.Wait()

	ready := true
	for _, res := range results {
		ready = ready && res.OK
	}
	return results, ready
}
