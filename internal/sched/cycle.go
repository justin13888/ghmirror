//go:build unix

package sched

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// CycleResult reports what one cycle did.
type CycleResult struct {
	// ID is the cycle_id on the cycle's log lines.
	ID string
	// Paused is why nothing was synced, or "".
	Paused string
	// DiscoveryErr is why discovery changed nothing, or nil.
	DiscoveryErr error
	// Dispatched is the number of repositories handed to the workers; OK,
	// Failed, Skipped and Canceled say how they ended.
	Dispatched int
	OK         int
	Failed     int
	Skipped    int
	Canceled   int
	// Completed is true when the listing was complete, nothing was paused
	// and every dispatched repository finished: the cycle the healthcheck
	// ping and the last-cycle timestamp stand for. Repositories that
	// failed do not make a cycle incomplete; they have their own state.
	Completed bool
	Duration  time.Duration
}

// cycle is one round of discovery and dispatch, and the bookkeeping for
// the work it started.
type cycle struct {
	id    string
	start time.Time
	log   *slog.Logger
	span  trace.Span
	// wg counts the work this cycle started.
	wg           sync.WaitGroup
	paused       string
	discoveryErr error
	dispatched   int

	mu       sync.Mutex
	outcomes map[string]int
}

func (c *cycle) count(outcome string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outcomes[outcome]++
}

// begin does the part of a cycle that must not overlap with another
// cycle's: the disk guard, starting retention, discovery and dispatch. It
// does not wait for the work it starts.
func (s *Scheduler) begin(parent context.Context) (context.Context, *cycle) {
	s.mu.Lock()
	s.seq++
	seq := s.seq
	s.mu.Unlock()
	c := &cycle{id: s.runID + "-" + strconv.Itoa(seq), start: s.clock.Now(), outcomes: map[string]int{}}
	c.log = s.log.With("cycle_id", c.id)
	ctx, span := s.tracer.Start(parent, "sync cycle", trace.WithAttributes(attribute.String("cycle.id", c.id)))
	c.span = span

	tripped := s.guard.Check()
	s.retain(ctx, c, tripped)
	if c.paused, _ = s.paused(tripped); c.paused != "" {
		c.log.WarnContext(ctx, "cycle paused: nothing is fetched", "reason", c.paused)
		return ctx, c
	}
	c.discoveryErr = s.discover(ctx, c.log)
	s.noteDiscovery(ctx, c)
	// Discovery may have run into the rate limit; the pause covers git
	// fetches too.
	if c.paused, _ = s.paused(false); c.paused != "" {
		c.log.WarnContext(ctx, "cycle paused: nothing is fetched", "reason", c.paused)
		return ctx, c
	}
	if ctx.Err() == nil { // not while shutting down
		s.dispatch(ctx, c)
	}
	return ctx, c
}

func (s *Scheduler) noteDiscovery(ctx context.Context, c *cycle) {
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.discoveryErr != nil {
		s.metrics.Discovery.WithLabelValues("incomplete").Inc()
		s.status.DiscoveryError = c.discoveryErr.Error()
		c.log.WarnContext(ctx, "discovery incomplete: repository states are left as they are", "error", c.discoveryErr.Error())
		return
	}
	s.metrics.Discovery.WithLabelValues("complete").Inc()
	s.status.DiscoveryError = ""
	s.status.LastDiscoveryAt = s.clock.Now()
}

// retain starts the retention pass when one is due, or at once when the
// disk guard has just tripped: expiring history is how space comes back.
// Removing expired repositories happens here, before discovery, so that the
// two never disagree about a repository; expiring archives runs in the
// background, because it waits for each repository's mutex.
func (s *Scheduler) retain(ctx context.Context, c *cycle, tripped bool) {
	s.mu.Lock()
	if s.retaining {
		s.mu.Unlock()
		return
	}
	newlyTripped := tripped && !s.wasTripped
	s.wasTripped = tripped
	s.mu.Unlock()
	due, err := s.pass.Due(ctx)
	if err != nil {
		c.log.ErrorContext(ctx, "cannot tell whether retention is due", "error", err.Error())
	}
	if !due && !newlyTripped {
		return
	}
	if _, err := s.pass.RemoveExpired(ctx); err != nil {
		c.log.ErrorContext(ctx, "retention: removing expired repositories failed", "error", err.Error())
	}
	s.mu.Lock()
	s.retaining = true
	s.mu.Unlock()
	c.wg.Add(1)
	s.jobs.Go(func() {
		defer c.wg.Done()
		defer func() {
			s.mu.Lock()
			s.retaining = false
			s.mu.Unlock()
		}()
		if _, err := s.pass.ExpireArchives(ctx); err != nil && ctx.Err() == nil {
			c.log.ErrorContext(ctx, "retention pass had failures", "error", err.Error())
		}
	})
}

// dispatch hands every due repository that is not already queued or
// syncing to the workers.
func (s *Scheduler) dispatch(ctx context.Context, c *cycle) {
	due, err := s.state.DueRepos(ctx, s.clock.Now())
	if err != nil {
		c.log.ErrorContext(ctx, "cannot list due repositories", "error", err.Error())
		return
	}
	for _, r := range due {
		// Installation 0 marks a directory adopted from disk that no
		// listing has named yet: there is nowhere to fetch it from. A
		// repository the last complete listing did not name is on its way
		// to being orphaned, or back: fetching it would fail, and each
		// failure would cost a new token.
		if r.InstallationID <= 0 || r.MissingCount > 0 || !s.claim(r.ID) {
			continue
		}
		c.dispatched++
		c.wg.Add(1)
		s.jobs.Go(func() {
			defer c.wg.Done()
			defer s.release(r.ID)
			s.job(ctx, c, r.ID)
		})
	}
}

func (s *Scheduler) claim(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight[id] {
		return false
	}
	s.inflight[id] = true
	return true
}

func (s *Scheduler) release(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inflight, id)
}

// finish waits for the work the cycle started and reports on it.
func (s *Scheduler) finish(ctx context.Context, c *cycle) CycleResult {
	c.wg.Wait()
	defer c.span.End()
	res := CycleResult{
		ID: c.id, Paused: c.paused, DiscoveryErr: c.discoveryErr, Dispatched: c.dispatched,
		OK: c.outcomes[outcomeOK], Failed: c.outcomes[outcomeError],
		Skipped: c.outcomes[outcomeSkipped], Canceled: c.outcomes[outcomeCanceled],
	}
	if ctx.Err() != nil {
		return res // shutting down: this cycle is neither complete nor reported
	}
	now := s.clock.Now()
	res.Duration = now.Sub(c.start)
	res.Completed = c.paused == "" && c.discoveryErr == nil
	s.metrics.CycleDuration.WithLabelValues().Observe(res.Duration.Seconds())
	if counts, err := s.state.CountByStatus(ctx); err == nil {
		s.metrics.Repos.Reset()
		for status, n := range counts {
			s.metrics.Repos.WithLabelValues(string(status)).Set(float64(n))
		}
	}
	s.mu.Lock()
	s.status.CycleID = c.id
	// Cycles can finish out of order; the newest completed one counts.
	newest := res.Completed && !now.Before(s.status.LastCycleAt)
	if newest {
		s.status.LastCycleAt, s.status.LastCycleDuration = now, res.Duration
	}
	s.mu.Unlock()
	c.log.InfoContext(ctx, "cycle finished", "completed", res.Completed, "paused", res.Paused,
		"dispatched", res.Dispatched, "ok", res.OK, "failed", res.Failed, "skipped", res.Skipped,
		"duration_seconds", res.Duration.Seconds())
	if !res.Completed {
		return res
	}
	if newest {
		s.metrics.LastCycle.Set(float64(now.Unix()))
		if err := s.state.SetMeta(ctx, MetaLastCycle, strconv.FormatInt(now.Unix(), 10)); err != nil {
			c.log.ErrorContext(ctx, "cannot record the completed cycle", "error", err.Error())
		}
	}
	s.ping(ctx, c)
	return res
}

// ping requests the healthcheck URL. A failure is logged and nothing more:
// the monitor on the other end notices a missing ping by itself. The URL
// often embeds a secret, so it is never logged.
func (s *Scheduler) ping(ctx context.Context, c *cycle) {
	if s.pingURL == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, pingTimeout) //nolint:govet // shadowing on purpose
	defer cancel()
	err := func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.pingURL, nil)
		if err != nil {
			return errors.New("the URL does not parse")
		}
		req.Header.Set("User-Agent", "ghmirror")
		resp, err := s.http.Do(req)
		if err != nil {
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				return urlErr.Err
			}
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return nil
	}()
	if err != nil {
		c.log.WarnContext(ctx, "healthcheck ping failed", "error", err.Error())
	}
}
