//go:build unix

package retention

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/justin13888/ghmirror/internal/archive"
	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// DefaultInterval is the time between retention passes.
	DefaultInterval = 24 * time.Hour
	// MetaLastRun is the state meta key holding the Unix time the last
	// pass finished.
	MetaLastRun = "retention_last_run"
)

// LFSCollector removes the LFS objects nothing references any more
// (lfs.Mirror).
type LFSCollector interface {
	// Refresh brings what every repository references up to date.
	Refresh(ctx context.Context) error
	// Collect does that and removes what nothing references.
	Collect(ctx context.Context) (lfs.Collected, error)
}

// Archive removes issues, pull requests and releases (archive.Archive).
type Archive interface {
	// Expire removes what upstream changed or deleted before the cutoff.
	Expire(ctx context.Context, cutoff time.Time) (archive.Removed, error)
	// Remove removes everything of a repository.
	Remove(ctx context.Context, repoID int64) error
}

// Options configures a Pass. State and Mirrors are required.
type Options struct {
	State   *state.Store
	Mirrors *mirror.Store
	// Retention is the window (config.Retention); zero keeps everything
	// forever.
	Retention time.Duration
	// LFS removes the LFS objects nothing references any more; nil when
	// LFS is off, and then stored objects are left alone.
	LFS LFSCollector
	// Archive removes archived issues, pull requests and releases; nil: none.
	Archive Archive
	// Interval is the time between passes; DefaultInterval when zero.
	Interval time.Duration
	Clock    clock.Clock
	Logger   *slog.Logger
	Metrics  *obs.Metrics
}

// Pass is the retention pass. It is the only caller of the operations that
// delete history: mirror.Repo.ExpireArchive, mirror.Store.Remove,
// lfs.Mirror.Collect, archive.Archive.Expire and archive.Archive.Remove.
type Pass struct {
	state     *state.Store
	mirrors   *mirror.Store
	lfs       LFSCollector
	archive   Archive
	retention time.Duration
	interval  time.Duration
	clock     clock.Clock
	log       *slog.Logger
	metrics   *obs.Metrics
}

// Result reports what a pass did.
type Result struct {
	// Repos is the number of repositories whose archive was examined.
	Repos int
	// PrunedRefs is the number of archive refs deleted.
	PrunedRefs int
	// ReclaimedBytes is the disk space repacking freed.
	ReclaimedBytes int64
	// RemovedRepos is the number of repositories removed entirely.
	RemovedRepos int
	// LFS is what was removed of the LFS objects.
	LFS lfs.Collected
	// Archive is what was removed of issues, pull requests and releases.
	Archive archive.Removed
	// Failed is the number of repositories the pass could not finish.
	Failed int
}

// New validates the options and returns a Pass.
func New(opts Options) (*Pass, error) {
	if opts.State == nil || opts.Mirrors == nil {
		return nil, errors.New("retention: Options.State and Options.Mirrors are required")
	}
	if opts.Retention < 0 || opts.Interval < 0 {
		return nil, errors.New("retention: negative retention or interval")
	}
	p := &Pass{
		state: opts.State, mirrors: opts.Mirrors, lfs: opts.LFS, archive: opts.Archive, retention: opts.Retention, interval: opts.Interval,
		clock: opts.Clock, log: opts.Logger, metrics: opts.Metrics,
	}
	if p.interval == 0 {
		p.interval = DefaultInterval
	}
	if p.clock == nil {
		p.clock = clock.System{}
	}
	if p.log == nil {
		p.log = obs.Discard()
	}
	if p.metrics == nil {
		p.metrics = obs.NewMetrics()
	}
	return p, nil
}

// Forever reports whether nothing ever expires.
func (p *Pass) Forever() bool { return p.retention == 0 }

// LastPass returns when the last pass finished; the zero time when none has.
func (p *Pass) LastPass(ctx context.Context) (time.Time, error) {
	v, ok, err := p.state.Meta(ctx, MetaLastRun)
	if err != nil || !ok {
		return time.Time{}, err
	}
	if secs, perr := strconv.ParseInt(v, 10, 64); perr == nil {
		return time.Unix(secs, 0).UTC(), nil
	}
	return time.Time{}, nil // unreadable: as if there had been none
}

// Due reports whether a pass should run now: none has finished yet, the
// last one is an interval old, or the clock went backwards past it.
func (p *Pass) Due(ctx context.Context) (bool, error) {
	last, err := p.LastPass(ctx)
	if err != nil {
		return false, err
	}
	now := p.clock.Now()
	return last.IsZero() || now.Before(last) || now.Sub(last) >= p.interval, nil
}

// Run is one whole pass: RemoveExpired, then ExpireArchives.
func (p *Pass) Run(ctx context.Context) (Result, error) {
	removed, err := p.RemoveExpired(ctx)
	res, err2 := p.ExpireArchives(ctx)
	res.RemovedRepos = removed
	return res, errors.Join(err, err2)
}

// RemoveExpired deletes the repositories that have been orphaned, or
// skipped after having been cloned, for longer than the window, and marks
// their state rows expired. The caller must not run discovery at the same
// time: a repository that reappears must not be removed under it.
func (p *Pass) RemoveExpired(ctx context.Context) (int, error) {
	if p.Forever() {
		return 0, nil
	}
	now := p.clock.Now()
	rows, err := p.state.ExpiredOrphans(ctx, now.Add(-p.retention))
	if err != nil {
		return 0, fmt.Errorf("retention: %w", err)
	}
	removed := 0
	var errs []error
	for _, row := range rows {
		log := p.log.With("repo_id", row.ID)
		had, size, err := p.remove(ctx, row.ID)
		if err != nil {
			log.ErrorContext(ctx, "retention: cannot remove repository", "error", err.Error())
			errs = append(errs, err)
			continue
		}
		if !had && row.Status == state.StatusSkipped {
			continue // filtered and never cloned: there is nothing to expire
		}
		if err := p.state.SetStatus(ctx, row.ID, state.StatusExpired, now); err != nil {
			errs = append(errs, fmt.Errorf("retention: %w", err))
			continue
		}
		if err := p.state.ForgetUsage(ctx, row.ID); err != nil {
			errs = append(errs, fmt.Errorf("retention: %w", err))
		}
		if had {
			removed++
			p.metrics.RemovedRepos.Inc()
			p.metrics.RemovedRepoBytes.Add(float64(size))
			log.InfoContext(ctx, "retention: removed repository past the window",
				"status", string(row.Status), "since", row.OrphanedAt.Format(time.RFC3339), "bytes", size)
		}
	}
	return removed, errors.Join(errs...)
}

// remove deletes one repository; had is false when it was not on disk.
func (p *Pass) remove(ctx context.Context, id int64) (had bool, size int64, err error) {
	if p.archive != nil {
		if err := p.archive.Remove(ctx, id); err != nil {
			return false, 0, fmt.Errorf("retention: %w", err)
		}
	}
	m, err := p.mirrors.Open(id)
	if errors.Is(err, mirror.ErrNotExist) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	if size, err = m.Size(); err != nil {
		size = 0 // the size only feeds a metric
	}
	if err := p.mirrors.Remove(ctx, id); err != nil {
		return false, 0, err
	}
	return true, size, nil
}

// ExpireArchives deletes, in every repository on disk, the archive refs
// older than the window and reclaims their objects, one repository at a
// time under its mutex, and then the LFS objects only those referenced. A
// repository that fails does not stop the others. It records the pass as
// finished unless ctx was cancelled.
func (p *Pass) ExpireArchives(ctx context.Context) (Result, error) {
	var res Result
	var errs []error
	if !p.Forever() {
		ids, err := p.mirrors.IDs()
		if err != nil {
			p.metrics.RetentionPasses.WithLabelValues("error").Inc()
			return res, fmt.Errorf("retention: %w", err)
		}
		cutoff := p.clock.Now().Add(-p.retention)
		for _, id := range ids {
			if ctx.Err() != nil {
				return res, fmt.Errorf("retention: %w", ctx.Err())
			}
			res.Repos++
			if err := p.expire(ctx, id, cutoff, &res); err != nil {
				res.Failed++
				errs = append(errs, err)
				p.log.ErrorContext(ctx, "retention: cannot expire archive", "repo_id", id, "error", err.Error())
			}
		}
		if p.archive != nil {
			if res.Archive, err = p.archive.Expire(ctx, cutoff); err != nil && ctx.Err() == nil {
				errs = append(errs, fmt.Errorf("retention: %w", err))
				p.log.ErrorContext(ctx, "retention: issues, pull requests and releases", "error", err.Error())
			}
		}
	}
	// Last: what has just expired no longer references anything.
	if err := p.collectLFS(ctx, &res); err != nil && ctx.Err() == nil {
		errs = append(errs, err)
		p.log.ErrorContext(ctx, "retention: LFS objects", "error", err.Error())
	}
	if ctx.Err() != nil {
		return res, fmt.Errorf("retention: %w", ctx.Err())
	}
	outcome := "ok"
	if len(errs) > 0 {
		outcome = "error"
	}
	p.metrics.RetentionPasses.WithLabelValues(outcome).Inc()
	if err := p.state.SetMeta(ctx, MetaLastRun, strconv.FormatInt(p.clock.Now().Unix(), 10)); err != nil {
		errs = append(errs, fmt.Errorf("retention: %w", err))
	}
	p.log.InfoContext(ctx, "retention pass finished", "repos", res.Repos, "pruned_refs", res.PrunedRefs,
		"reclaimed_bytes", res.ReclaimedBytes, "archive_items", res.Archive.Items, "archive_bytes", res.Archive.Bytes, "lfs_objects", res.LFS.Objects, "lfs_bytes", res.LFS.Bytes, "failed", res.Failed)
	return res, errors.Join(errs...)
}

// collectLFS removes the LFS objects nothing references any more. When
// nothing expires it removes none, and only refreshes what the repositories
// that are not synced any more reference.
func (p *Pass) collectLFS(ctx context.Context, res *Result) (err error) {
	if p.lfs == nil {
		return nil
	}
	if p.Forever() {
		err = p.lfs.Refresh(ctx)
	} else {
		res.LFS, err = p.lfs.Collect(ctx)
	}
	if err != nil {
		return fmt.Errorf("retention: %w", err)
	}
	return nil
}

func (p *Pass) expire(ctx context.Context, id int64, cutoff time.Time, res *Result) error {
	m, err := p.mirrors.Open(id)
	if errors.Is(err, mirror.ErrNotExist) {
		return nil // removed since it was listed
	}
	if err != nil {
		return err
	}
	out, err := m.ExpireArchive(ctx, cutoff)
	res.PrunedRefs += len(out.Refs)
	res.ReclaimedBytes += out.ReclaimedBytes
	if err != nil {
		if errors.Is(err, mirror.ErrNotExist) {
			return nil
		}
		return err
	}
	if len(out.Refs) == 0 && out.ReclaimedBytes == 0 {
		return nil
	}
	p.log.InfoContext(ctx, "retention: expired archive refs", "repo_id", id,
		"refs", len(out.Refs), "reclaimed_bytes", out.ReclaimedBytes)
	size, err := m.Size()
	if err != nil {
		return err
	}
	if err := p.state.SetSize(ctx, id, size); err != nil && !errors.Is(err, state.ErrNotFound) {
		return fmt.Errorf("retention: %w", err)
	}
	return nil
}
