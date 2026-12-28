//go:build unix

package sched

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/retention"
	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// usageInterval is the minimum time between two measurements of one
	// repository, except after retention has removed something from it.
	usageInterval = time.Hour
	// lfsPointerLimit is the size a pointer file is smaller than.
	lfsPointerLimit = 1024
)

// StorageOptions is what the storage pages show next to the measurements.
type StorageOptions struct {
	// DataDir and LFSDir are where the volumes are measured.
	DataDir string
	LFSDir  string
	MinFree config.MinFree
	// LFSMinFree is the threshold of the volume of LFSDir, LFSMaxTotal the
	// cap on all LFS objects together; zero is none.
	LFSMinFree  config.MinFree
	LFSMaxTotal int64
	// Retention is the window; zero keeps everything.
	Retention time.Duration
}

// repoUsage is what the scheduler remembers of a repository's measurement.
type repoUsage struct {
	// at is when it was last attempted.
	at time.Time
	// refs counts the times its refs have changed, plus one; seen and lfs are
	// what refs was and what was known of its LFS objects when the
	// measurement was last found to be current.
	refs, seen int
	lfs        string
	// forced asks for a measurement that does not wait for its turn.
	forced bool
}

// usageOf returns what is remembered of a repository. The caller holds s.mu.
func (s *Scheduler) usageOf(id int64) *repoUsage {
	u, ok := s.usage[id]
	if !ok {
		u = &repoUsage{refs: 1}
		s.usage[id] = u
	}
	return u
}

// usageStale notes that the refs of a repository have changed.
func (s *Scheduler) usageStale(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.usageOf(id).refs++
}

// measure starts measuring a repository unless nothing has changed or it was
// done less than usageInterval ago; force ignores the latter.
func (s *Scheduler) measure(ctx context.Context, c *cycle, id int64, force bool) {
	s.mu.Lock()
	u := s.usageOf(id)
	u.forced = u.forced || force
	busy := s.measuring[id]
	s.measuring[id] = true
	s.mu.Unlock()
	if busy {
		return // what it misses is found by the next one
	}
	c.after.Add(1)
	s.jobs.Go(func() {
		defer c.after.Done()
		select {
		case s.usageSem <- struct{}{}:
			defer func() { <-s.usageSem }()
		case <-ctx.Done():
		}
		for {
			if ctx.Err() == nil {
				err := s.measureOne(ctx, id)
				if err != nil && ctx.Err() == nil && !errors.Is(err, mirror.ErrNotExist) {
					s.metrics.StorageMeasurements.WithLabelValues("error").Inc()
					c.log.WarnContext(ctx, "cannot measure what the repository holds", "repo_id", id, "error", err.Error())
				}
			}
			s.mu.Lock()
			if !u.forced || ctx.Err() != nil {
				delete(s.measuring, id)
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
		}
	})
}

// measureOne measures a repository if something changed since the last time.
func (s *Scheduler) measureOne(ctx context.Context, id int64) error {
	now := s.clock.Now()
	s.mu.Lock()
	u := s.usageOf(id)
	force, refs := u.forced, u.refs
	u.forced = false
	s.mu.Unlock()
	last, measured, err := s.state.RepoUsage(ctx, id)
	if err != nil {
		return err
	}
	objects, err := s.lfsKey(ctx, id, last)
	if err != nil {
		return err
	}
	s.mu.Lock()
	current, at := u.seen == refs && u.lfs == objects, u.at
	s.mu.Unlock()
	if current {
		return nil
	}
	if last.MeasuredAt.After(at) {
		at = last.MeasuredAt // by an earlier process
	}
	if !force && !at.IsZero() && !now.Before(at) && now.Sub(at) < usageInterval {
		return nil
	}
	m, err := s.mirrors.Open(id)
	if err != nil {
		return err
	}
	// Before the measurement: a change in the middle of it leaves a key that
	// does not match, and so another one follows.
	key, err := m.UsageKey(ctx)
	if err != nil {
		return err
	}
	key += " " + objects
	// The refs do not tell when retention gets to free what an earlier pass,
	// which failed half way, had already let go of.
	size, err := m.Size()
	if err != nil {
		return err
	}
	s.mu.Lock()
	if measured && last.Key == key && last.Git() == size {
		u.seen, u.lfs = refs, objects
		s.mu.Unlock()
		return nil
	}
	u.at = now // a failure waits for its turn too
	s.mu.Unlock()
	if err := s.takeUsage(ctx, id, m, key, now); err != nil {
		return err
	}
	s.metrics.StorageMeasurements.WithLabelValues("ok").Inc()
	s.mu.Lock()
	s.usageChanged = true
	s.mu.Unlock()
	return nil
}

// lfsKey identifies the stored LFS objects a repository references, and how
// much of them others do.
func (s *Scheduler) lfsKey(ctx context.Context, id int64, last state.RepoUsage) (string, error) {
	if s.lfs == nil {
		return "", nil
	}
	sum, err := s.state.LFSOfRepo(ctx, id)
	return fmt.Sprintf("lfs %d %d %d", sum.Objects, sum.Bytes, last.LFSShared), err
}

// takeUsage measures a repository and records it.
func (s *Scheduler) takeUsage(ctx context.Context, id int64, m *mirror.Repo, key string, now time.Time) error {
	var opts mirror.UsageOptions
	var stored map[string]state.StoredLFS
	if s.lfs != nil {
		var err error
		if stored, err = s.state.StoredLFSOfRepo(ctx, id); err != nil {
			return err
		}
		opts.AttachmentLimit = lfsPointerLimit
		opts.Attachment = func(content []byte) (mirror.Attachment, bool) {
			o, ok := lfs.ParsePointer(content)
			if !ok {
				return mirror.Attachment{}, false
			}
			// One that is not stored takes no space.
			have, ok := stored[o.OID]
			return mirror.Attachment{Key: o.OID, Size: have.Size, Shared: have.Shared}, ok && have.Size == o.Size
		}
	}
	u, err := m.Usage(ctx, opts)
	if err != nil {
		return err
	}
	// What is stored and not among the attachments found is in every
	// snapshot.
	var common int64
	for _, o := range stored {
		common += o.Size
	}
	common -= u.Attached
	snapshots := make([]state.SnapshotUsage, 0, len(u.Snapshots))
	for _, n := range u.Snapshots {
		row := state.SnapshotUsage{TakenAt: n.Time, Expired: n.Expired, ArchivedAt: n.ArchivedAt}
		if !n.Expired && !u.Unattributed {
			row.Git, row.GitOwn = n.Referenced, n.Exclusive
			row.LFS, row.LFSOwn = common+n.Attached, n.AttachedExclusive
		}
		snapshots = append(snapshots, row)
	}
	if s.lfs != nil && !u.Unattributed {
		if err := s.state.SetLFSRetained(ctx, id, u.RetainedKeys); err != nil {
			return err
		}
	}
	return s.state.RecordUsage(ctx, id, state.RepoUsage{
		UsageBytes: state.UsageBytes{GitLive: u.Live, GitRetained: u.Retained, GitOther: max(u.Disk-u.Live-u.Retained, 0)},
		MeasuredAt: now, Key: key, Snapshots: u.Logged, Unattributed: u.Unattributed,
	}, snapshots)
}

// measureAll asks for every repository on disk, synced any more or not.
// Retention calls it when it is done. The sums are due whatever comes of it:
// a repository or an LFS object may have been removed.
func (s *Scheduler) measureAll(ctx context.Context, c *cycle) {
	s.mu.Lock()
	s.usageChanged = true
	s.mu.Unlock()
	ids, err := s.mirrors.IDs()
	if err != nil {
		c.log.ErrorContext(ctx, "cannot list the repositories to measure", "error", err.Error())
		return
	}
	for _, id := range ids {
		s.usageStale(id)
		s.measure(ctx, c, id, true)
	}
}

// summarise brings the volumes, the totals and today's samples up to date.
func (s *Scheduler) summarise(ctx context.Context, c *cycle) {
	if ctx.Err() != nil {
		return
	}
	s.summarising.Lock()
	defer s.summarising.Unlock()
	if err := s.state.SetStorage(ctx, s.volumes(ctx, c)); err != nil {
		c.log.ErrorContext(ctx, "cannot record the volumes", "error", err.Error())
	}
	now := s.clock.Now()
	day := now.UTC().Format(time.DateOnly)
	// Old samples are deleted by age, as retention deletes: only on a clock
	// that can be trusted. One that cannot leaves that for later.
	prune := s.clockTrusted()
	s.mu.Lock()
	due := s.usageChanged || s.usageDay != day || (prune && s.pruneOwed)
	s.usageChanged = false
	s.mu.Unlock()
	if !due {
		return
	}
	total, err := s.state.SummariseUsage(ctx, now, prune)
	var waiting int
	if err == nil {
		_, waiting, err = s.state.CountMeasured(ctx, "")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.usageChanged = true // again in the next cycle
		if ctx.Err() == nil {
			c.log.ErrorContext(ctx, "cannot sum up the storage usage", "error", err.Error())
		}
		return
	}
	s.usageDay = day
	s.pruneOwed = !prune
	for kind, n := range map[string]int64{"live": total.GitLive, "retained": total.GitRetained, "other": total.GitOther} {
		s.metrics.StorageGit.WithLabelValues(kind).Set(float64(n))
	}
	for kind, n := range map[string]int64{"live": total.LFS - total.LFSRetained, "retained": total.LFSRetained} {
		s.metrics.StorageLFS.WithLabelValues(kind).Set(float64(n))
	}
	for kind, n := range map[string]int64{"live": total.Archive - total.ArchiveRetained, "retained": total.ArchiveRetained} {
		s.metrics.StorageArchive.WithLabelValues(kind).Set(float64(n))
	}
	s.metrics.StorageUnmeasured.Set(float64(waiting))
}

// volumes describes the volumes and the limits. A volume that cannot be
// measured is left out; the guards report that.
func (s *Scheduler) volumes(ctx context.Context, c *cycle) state.Storage {
	o := s.storage
	out := state.Storage{Retention: o.Retention, LFS: s.lfs != nil, LFSMaxTotal: o.LFSMaxTotal}
	if free, total := s.guard.Usage(); total > 0 {
		out.Volumes = append(out.Volumes, volume(free, total, o.MinFree))
		out.Volumes[0].Git = true
	}
	if s.lfs == nil || o.LFSDir == "" {
		return out
	}
	if len(out.Volumes) == 1 && sameVolume(o.DataDir, o.LFSDir) {
		out.Volumes[0].LFS = true
		return out
	}
	free, total, err := retention.Statfs(o.LFSDir)
	if err != nil {
		c.log.WarnContext(ctx, "cannot measure the volume of the LFS objects", "error", err.Error())
		return out
	}
	v := volume(free, total, o.LFSMinFree)
	v.LFS = true
	out.Volumes = append(out.Volumes, v)
	return out
}

func volume(free, total uint64, limit config.MinFree) state.StorageVolume {
	minFree := limit.Bytes
	if minFree == 0 {
		minFree = uint64(float64(total) * limit.Percent / 100)
	}
	return state.StorageVolume{Free: int64(free), Total: int64(total), MinFree: int64(minFree)} //nolint:gosec // G115: sizes of volumes
}

// sameVolume reports whether two directories are on one file system.
func sameVolume(a, b string) bool {
	device := func(path string) (uint64, bool) {
		info, err := os.Stat(path)
		if err != nil {
			return 0, false
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return 0, false
		}
		return uint64(st.Dev), true //nolint:gosec,unconvert // G115: only compared; the field's type varies by OS
	}
	x, okX := device(a)
	y, okY := device(b)
	return okX && okY && x == y
}
