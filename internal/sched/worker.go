//go:build unix

package sched

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/state"
)

// Outcomes of one repository sync, as counted in the metrics.
const (
	outcomeOK       = "ok"
	outcomeError    = "error"
	outcomeSkipped  = "skipped"
	outcomeCanceled = "canceled"
)

// errNoCredentials wraps a failure to get an installation token. That is
// the API's failure, not the repository's: the repository is skipped and
// keeps its status.
var errNoCredentials = errors.New("no installation token")

// job syncs one repository on a worker slot.
func (s *Scheduler) job(ctx context.Context, c *cycle, id int64) {
	outcome := outcomeCanceled
	select {
	case s.sem <- struct{}{}:
		outcome = s.syncRepo(ctx, c, id)
		<-s.sem
		if outcome == outcomeOK {
			if !s.fetchLFS(ctx, c, id) {
				s.measure(ctx, c, id, false)
			}
			s.readArchive(ctx, c, id)
		}
	case <-ctx.Done():
	}
	s.metrics.SyncOutcomes.WithLabelValues(outcome).Inc()
	c.count(outcome)
}

// syncRepo syncs a repository, again at once while upstream keeps moving
// under the fetch.
func (s *Scheduler) syncRepo(ctx context.Context, c *cycle, id int64) string {
	log := c.log.With("repo_id", id)
	ctx, span := s.tracer.Start(ctx, "repository sync", trace.WithAttributes(attribute.Int64("repo.id", id)))
	defer span.End()
	outcome := outcomeOK
	for attempt := 0; attempt <= maxRepolls; attempt++ {
		var repoll bool
		if repoll, outcome = s.syncOnce(ctx, log, id); !repoll {
			break
		}
		log.InfoContext(ctx, "upstream moved during the sync: syncing again")
	}
	span.SetAttributes(attribute.String("sync.outcome", outcome))
	if outcome == outcomeError {
		span.SetStatus(codes.Error, "sync failed")
	}
	return outcome
}

// syncOnce is one sync and its bookkeeping in the state DB.
func (s *Scheduler) syncOnce(ctx context.Context, log *slog.Logger, id int64) (repoll bool, outcome string) {
	// The cycle checked both before dispatch; the repository may have
	// waited for a worker since.
	if s.guard.Recheck() || !s.gh.PausedUntil().IsZero() {
		return false, outcomeSkipped
	}
	row, err := s.state.GetRepo(ctx, id)
	if err != nil || !row.Status.Syncable() {
		return false, outcomeSkipped
	}
	// What a finished sync did is recorded even if shutdown began meanwhile.
	record := context.WithoutCancel(ctx)
	m, res, token, err := s.fetch(ctx, row)
	now := s.clock.Now()
	switch {
	case err == nil:
	case ctx.Err() != nil:
		// Shutdown, not a failure: the next start recovers the repository.
		return false, outcomeCanceled
	case errors.Is(err, errNoCredentials):
		log.WarnContext(ctx, "sync skipped: no installation token", "name", row.FullName, "error", err.Error())
		return false, outcomeSkipped
	default:
		text := scrub(err.Error(), token)
		next := now.Add(s.backoff(row.FailCount + 1))
		failures, rerr := s.state.RecordFailure(record, id, now, text, next)
		if rerr != nil {
			log.ErrorContext(ctx, "cannot record the failed sync", "error", rerr.Error())
		}
		log.WarnContext(ctx, "sync failed", "name", row.FullName, "error", text,
			"fail_count", failures, "next_attempt", next.UTC().Format(time.RFC3339))
		return false, outcomeError
	}
	if res.Changed {
		s.usageStale(id)
		s.maintain(ctx, log, m)
	}
	size, err := m.Size()
	if err != nil {
		log.WarnContext(ctx, "cannot measure the repository", "error", err.Error())
		size = row.SizeBytes
	}
	if err := s.state.RecordSuccess(record, id, now, size); err != nil {
		log.ErrorContext(ctx, "cannot record the sync", "error", err.Error())
	}
	log.InfoContext(ctx, "synced", "name", row.FullName, "changed", res.Changed, "changes", len(res.Changes),
		"archived", len(res.ArchiveRefs), "size_bytes", size)
	return res.Repoll, outcomeOK
}

// fetch creates the mirror on its first sync and syncs it with the
// installation's token. When git reports an authentication failure the
// token is replaced once and the sync retried once: tokens can be revoked
// or expire early, and that must not count as a failed sync. The token last
// used is returned so that it can be scrubbed from the error.
func (s *Scheduler) fetch(ctx context.Context, row state.Repo) (*mirror.Repo, mirror.SyncResult, string, error) {
	// The token first: a first sync that cannot get one must not leave an
	// empty repository behind.
	creds, err := s.gh.Credentials(ctx, row.InstallationID)
	if err != nil {
		return nil, mirror.SyncResult{}, "", fmt.Errorf("%w: %w", errNoCredentials, err)
	}
	m, err := s.mirrors.Init(ctx, row.ID)
	if err != nil {
		return nil, mirror.SyncResult{}, "", err
	}
	url := s.gh.RemoteURL(row.FullName)
	res, err := m.Sync(ctx, url, creds)
	if gitx.IsAuthFailure(err) && ctx.Err() == nil {
		stale := creds
		if creds, err = s.gh.RefreshCredentials(ctx, row.InstallationID, stale); err != nil {
			return nil, mirror.SyncResult{}, stale.Password, fmt.Errorf("%w: %w", errNoCredentials, err)
		}
		res, err = m.Sync(ctx, url, creds)
	}
	return m, res, creds.Password, err
}

// scrub removes the token from text about to be stored or logged. gitx
// already redacts what git prints; this is the second line of defence.
func scrub(text, token string) string {
	if token == "" {
		return text
	}
	return strings.ReplaceAll(text, token, "[REDACTED]")
}

// maintain runs maintenance after a sync that changed the repository, at
// most once a day per repository. The time is kept in memory: a restart
// costs at most one extra, non-deleting maintenance run each.
func (s *Scheduler) maintain(ctx context.Context, log *slog.Logger, m *mirror.Repo) {
	// The disk may have filled up during the fetch; a repack needs room.
	if s.guard.Recheck() {
		return
	}
	now := s.clock.Now()
	s.mu.Lock()
	last, done := s.maintained[m.ID()]
	due := !done || now.Sub(last) >= maintenanceInterval || now.Before(last)
	if due {
		s.maintained[m.ID()] = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	if err := m.Maintain(ctx); err != nil && ctx.Err() == nil {
		// The refs are synced; a failed repack is retried with the next
		// maintenance and the mirror sweeps what it left behind.
		log.WarnContext(ctx, "maintenance failed", "error", err.Error())
	}
}

// backoff is the delay before the next attempt after the given number of
// consecutive failures: the poll interval doubled per failure, capped at
// MaxBackoff, with the upper half of it random so that repositories that
// failed together do not retry together.
func (s *Scheduler) backoff(failures int) time.Duration {
	d := min(s.poll, MaxBackoff)
	for i := 1; i < failures && d < MaxBackoff; i++ {
		d = min(d*2, MaxBackoff)
	}
	half := d / 2
	return half + time.Duration(s.rand()*float64(half))
}
