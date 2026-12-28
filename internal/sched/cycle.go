//go:build unix

package sched

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/justin13888/ghmirror/internal/retention"
	"github.com/justin13888/ghmirror/internal/state"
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
	wg sync.WaitGroup
	// after counts the LFS fetches, the reads of issues, pull requests and
	// releases, and the measurements it started. They are
	// not part of the cycle: it is finished when the git data is mirrored.
	after        sync.WaitGroup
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
// cycle's: the disk guard, discovery, starting retention and dispatch. It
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

	s.guard.Check()
	if c.paused, _ = s.paused(""); c.paused != "" {
		// The global rate-limit pause: not even discovery may ask.
		c.log.WarnContext(ctx, "cycle paused: nothing is fetched", "reason", c.paused)
		return ctx, c
	}
	// Discovery runs with a full disk too: it writes a few rows, and it is
	// what tells retention that the clock can be trusted.
	c.discoveryErr = s.discover(ctx, c.log)
	s.noteDiscovery(ctx, c)
	s.retain(ctx, c)
	// Discovery may have run into the global rate limit.
	if c.paused, _ = s.paused(s.guard.Reason()); c.paused != "" {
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
		c.log.WarnContext(ctx, "discovery incomplete: nothing is counted as missing", "error", c.discoveryErr.Error())
		return
	}
	s.metrics.Discovery.WithLabelValues("complete").Inc()
	s.status.DiscoveryError = ""
	s.status.LastDiscoveryAt = s.clock.Now()
}

// clockTrusted reports whether a complete discovery succeeded recently on
// the current clock. GitHub accepting the App JWT bounds the clock's error
// to minutes, and that is the evidence retention needs before it deletes
// anything by age: a clock that jumped years ahead while GitHub was
// unreachable must expire nothing.
func (s *Scheduler) clockTrusted() bool {
	s.mu.Lock()
	last := s.status.LastDiscoveryAt
	s.mu.Unlock()
	now := s.clock.Now()
	return !last.IsZero() && !now.Before(last) && now.Sub(last) <= max(2*s.poll, discoveryFreshness)
}

// retain starts the retention pass when one is due, or at once when the
// disk guard has just tripped: expiring history is how space comes back.
// It runs right after discovery, so a repository that has just reappeared
// is no longer an orphan when expired ones are removed; expiring archives
// runs in the background, because it waits for each repository's mutex.
// Nothing is deleted unless the clock is trusted (clockTrusted).
func (s *Scheduler) retain(ctx context.Context, c *cycle) {
	tripped := s.guard.Reason() == retention.PauseReason
	s.mu.Lock()
	if s.retaining {
		s.mu.Unlock()
		return
	}
	newlyTripped := tripped && !s.wasTripped
	s.mu.Unlock()
	due, err := s.pass.Due(ctx)
	if err != nil {
		c.log.ErrorContext(ctx, "cannot tell whether retention is due", "error", err.Error())
	}
	if !due && !newlyTripped {
		s.setWasTripped(tripped)
		return
	}
	if !s.clockTrusted() {
		// wasTripped stays as it was: the pass a trip asks for is still
		// owed when discovery succeeds.
		c.log.WarnContext(ctx, "retention postponed: no recent complete discovery vouches for the clock")
		return
	}
	s.setWasTripped(tripped)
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
		s.measureAll(ctx, c)
	})
}

func (s *Scheduler) setWasTripped(tripped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wasTripped = tripped
}

// dispatch hands every due repository that is not already queued or
// syncing to the workers, those never synced first, then the longest
// waiting. A repository keeps being fetched until it is actually orphaned:
// being absent from a listing or two changes nothing.
func (s *Scheduler) dispatch(ctx context.Context, c *cycle) {
	rows, err := s.state.ListRepos(ctx, state.ListFilter{
		Statuses: []state.Status{state.StatusPending, state.StatusOK, state.StatusFailing},
	})
	if err != nil {
		c.log.ErrorContext(ctx, "cannot list due repositories", "error", err.Error())
		return
	}
	now := s.clock.Now()
	sort.SliceStable(rows, func(i, j int) bool {
		if !rows[i].LastSyncAt.Equal(rows[j].LastSyncAt) {
			return rows[i].LastSyncAt.Before(rows[j].LastSyncAt)
		}
		return rows[i].ID < rows[j].ID
	})
	for _, r := range rows {
		// Installation 0 marks a directory adopted from disk that no
		// listing has named yet: there is nowhere to fetch it from.
		if r.InstallationID <= 0 || !due(r, now) || !s.claim(r.ID) {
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

// due reports whether a repository's next attempt has come. An attempt
// scheduled further ahead than any backoff can reach was scheduled by a
// clock that has since been set back; waiting for it could take years.
func due(r state.Repo, now time.Time) bool {
	next := r.NextAttemptAt
	return next.IsZero() || !next.After(now) || next.After(now.Add(MaxBackoff))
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
