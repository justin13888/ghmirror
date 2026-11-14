package mirror

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// reclaimMarker is a file in the repository directory that exists while
// archive refs have been deleted but their objects not yet reclaimed. It
// makes an interrupted ExpireArchive finish on the next call or recovery.
const reclaimMarker = "ghmirror-reclaim-pending"

// maintenanceCommands are the only commands Maintain runs. None of them
// deletes an object that is not also stored elsewhere.
var maintenanceCommands = [][]string{
	{"repack", "-d", "--quiet", "--geometric=2", "--write-midx"},
	{"commit-graph", "write", "--reachable", "--split"},
	{"pack-refs", "--all"},
}

func (r *Repo) gitLong(ctx context.Context, args ...string) error {
	_, err := r.store.git.Run(ctx, gitx.Cmd{Dir: r.dir, Args: args, Timeout: repackTimeout})
	return err
}

// Maintain consolidates packs, refreshes the commit graph and packs refs.
// It never removes an unreachable object.
func (r *Repo) Maintain(ctx context.Context) error {
	return r.mutate(ctx, func() error {
		for _, args := range maintenanceCommands {
			if err := r.gitLong(ctx, args...); err != nil {
				r.store.metrics.Maintenance.WithLabelValues("error").Inc()
				return fmt.Errorf("mirror: maintain repository %d: %w", r.id, err)
			}
		}
		r.store.metrics.Maintenance.WithLabelValues("ok").Inc()
		return nil
	})
}

// ExpireResult reports what an archive expiry removed.
type ExpireResult struct {
	// Refs are the archive refs that were deleted.
	Refs []string
	// ReclaimedBytes is how much smaller the repository is on disk.
	ReclaimedBytes int64
}

// ExpireArchive deletes the archive refs whose timestamp is strictly before
// the cut-off (one archived exactly at `before` is kept) and, if any were
// deleted, removes the objects only they kept alive. This is the only code
// path that deletes objects. Live refs and the snapshot log are never
// touched.
func (r *Repo) ExpireArchive(ctx context.Context, before time.Time) (ExpireResult, error) {
	var res ExpireResult
	err := r.mutate(ctx, func() error {
		var err error
		if res, err = r.expireArchive(ctx, before); err != nil {
			return fmt.Errorf("mirror: expire archive of repository %d: %w", r.id, err)
		}
		return nil
	})
	return res, err
}

func (r *Repo) expireArchive(ctx context.Context, before time.Time) (ExpireResult, error) {
	st, err := r.readState(ctx)
	if err != nil {
		return ExpireResult{}, err
	}
	var res ExpireResult
	var batch refBatch
	for _, a := range st.archives {
		if a.TS < before.Unix() {
			batch.delete(a.Ref, a.OID)
			res.Refs = append(res.Refs, a.Ref)
		}
	}
	if batch.n == 0 && !r.reclaimPending() {
		return res, nil
	}
	sizeBefore, err := r.Size()
	if err != nil {
		return ExpireResult{}, err
	}
	// The marker goes down before the refs do: if we are killed after the
	// deletion, recovery still knows there are objects to reclaim.
	marker := filepath.Join(r.dir, reclaimMarker)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		return ExpireResult{}, fmt.Errorf("mark reclaim pending: %w", err)
	}
	if err := r.updateRefs(ctx, &batch); err != nil {
		return ExpireResult{}, fmt.Errorf("delete archive refs: %w", err)
	}
	r.store.metrics.ArchiveRefsExpired.Add(float64(len(res.Refs)))
	if err := r.at(stepExpired); err != nil {
		return res, err
	}
	if err := r.reclaim(ctx); err != nil {
		return res, err
	}
	sizeAfter, err := r.Size()
	if err != nil {
		return res, err
	}
	res.ReclaimedBytes = max(sizeBefore-sizeAfter, 0)
	r.store.metrics.ReclaimedBytes.Add(float64(res.ReclaimedBytes))
	return res, nil
}

// stepExpired is the crash point between deleting archive refs and
// reclaiming their objects.
const stepExpired Step = "expired"

func (r *Repo) reclaimPending() bool {
	_, err := os.Stat(filepath.Join(r.dir, reclaimMarker))
	return err == nil
}

// reclaim drops every object no ref reaches, then clears the marker.
func (r *Repo) reclaim(ctx context.Context) error {
	if err := r.gitLong(ctx, "repack", "-a", "-d", "--quiet"); err != nil {
		return fmt.Errorf("reclaim: %w", err)
	}
	if err := r.gitLong(ctx, "prune", "--expire=now"); err != nil {
		return fmt.Errorf("reclaim: %w", err)
	}
	// A commit graph written before the prune may list commits that are
	// gone now; rewrite it from what is still reachable.
	if r.hasCommitGraph() {
		if err := r.gitLong(ctx, "commit-graph", "write", "--reachable", "--split=replace"); err != nil {
			return fmt.Errorf("reclaim: %w", err)
		}
	}
	if err := os.Remove(filepath.Join(r.dir, reclaimMarker)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reclaim: clear marker: %w", err)
	}
	return nil
}

func (r *Repo) hasCommitGraph() bool {
	info := filepath.Join(r.dir, "objects", "info")
	for _, name := range []string{"commit-graph", "commit-graphs"} {
		if _, err := os.Stat(filepath.Join(info, name)); err == nil {
			return true
		}
	}
	return false
}
