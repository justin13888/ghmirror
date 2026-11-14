package mirror

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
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
	unlock, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	for _, args := range maintenanceCommands {
		if err := r.gitLong(ctx, args...); err != nil {
			r.store.metrics.Maintenance.WithLabelValues("error").Inc()
			return fmt.Errorf("mirror: maintain repository %d: %w", r.id, err)
		}
	}
	r.store.metrics.Maintenance.WithLabelValues("ok").Inc()
	return nil
}

// RecoverResult reports what recovery found.
type RecoverResult struct {
	// Locks is the number of stale lock and keep files removed.
	Locks int
	// Tmp is the number of leftover temporary object files removed.
	Tmp int
	// Snapshot is the snapshot commit appended because the live refs had
	// moved past the log, or "".
	Snapshot string
}

// Recover repairs what a kill can leave behind: stale lock files, leftover
// temporary packs and objects, an unfinished object reclaim, and live refs
// that were applied but not logged. Only the single writer may call it,
// before any other work on the repository starts: a lock file is only known
// to be stale when no git process of ours can be running.
func (r *Repo) Recover(ctx context.Context) (RecoverResult, error) {
	unlock, err := r.lock(ctx)
	if err != nil {
		return RecoverResult{}, err
	}
	defer unlock()
	var res RecoverResult
	if res.Locks, res.Tmp, err = r.sweep(); err != nil {
		return res, fmt.Errorf("mirror: recover repository %d: %w", r.id, err)
	}
	r.store.metrics.RecoveredFiles.WithLabelValues("lock").Add(float64(res.Locks))
	r.store.metrics.RecoveredFiles.WithLabelValues("tmp").Add(float64(res.Tmp))
	if r.reclaimPending() {
		if err := r.reclaim(ctx); err != nil {
			return res, fmt.Errorf("mirror: recover repository %d: %w", r.id, err)
		}
	}
	st, err := r.readState(ctx)
	if err != nil {
		return res, fmt.Errorf("mirror: recover repository %d: %w", r.id, err)
	}
	if res.Snapshot, err = r.reconcile(ctx, st, nil); err != nil {
		return res, fmt.Errorf("mirror: recover repository %d: %w", r.id, err)
	}
	return res, nil
}

// sweep removes stale files. Ref names cannot end in ".lock" and object
// files never do, so every *.lock under the repository is a lock file. All
// access goes through an os.Root, so nothing outside the repository can be
// reached, whatever the tree contains.
func (r *Repo) sweep() (locks, tmp int, err error) {
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return 0, 0, fmt.Errorf("sweep stale files: %w", err)
	}
	defer func() { _ = root.Close() }()
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		name, parent := d.Name(), path.Dir(p)
		switch {
		case d.IsDir():
			// Quarantine directories of an interrupted object transfer.
			if parent == "objects" && strings.HasPrefix(name, "tmp_objdir-") {
				if err := root.RemoveAll(p); err != nil {
					return err
				}
				tmp++
				return fs.SkipDir
			}
			return nil
		case strings.HasSuffix(name, ".lock"),
			// A .keep is fetch's lock on a pack it has not referenced yet;
			// left behind, it would exempt the pack from every repack.
			parent == "objects/pack" && strings.HasSuffix(name, ".keep"):
			locks++
		case parent == "objects/pack" && (strings.HasPrefix(name, "tmp_") || strings.HasPrefix(name, ".tmp-")),
			path.Dir(parent) == "objects" && strings.HasPrefix(name, "tmp_obj_"):
			tmp++
		default:
			return nil
		}
		if err := root.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
	if err != nil {
		return locks, tmp, fmt.Errorf("sweep stale files: %w", err)
	}
	return locks, tmp, nil
}

// ExpireResult reports what an archive expiry removed.
type ExpireResult struct {
	// Refs are the archive refs that were deleted.
	Refs []string
	// ReclaimedBytes is how much smaller the repository is on disk.
	ReclaimedBytes int64
}

// ExpireArchive deletes archive refs older than before and, if any were
// deleted, removes the objects only they kept alive. This is the only code
// path that deletes objects. Live refs and the snapshot log are never
// touched.
func (r *Repo) ExpireArchive(ctx context.Context, before time.Time) (ExpireResult, error) {
	unlock, err := r.lock(ctx)
	if err != nil {
		return ExpireResult{}, err
	}
	defer unlock()
	res, err := r.expireArchive(ctx, before)
	if err != nil {
		return res, fmt.Errorf("mirror: expire archive of repository %d: %w", r.id, err)
	}
	return res, nil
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
