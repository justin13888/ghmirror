package mirror

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
)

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
	res.Locks, res.Tmp, err = r.sweep()
	r.countSwept(res.Locks, res.Tmp)
	if err != nil {
		return res, fmt.Errorf("mirror: recover repository %d: %w", r.id, err)
	}
	r.dirty = false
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
