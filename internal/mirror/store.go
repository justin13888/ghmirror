// Package mirror owns one bare repository per mirrored GitHub repository:
// creation, the crash-safe sync apply, the snapshot log, read queries,
// maintenance, recovery and archive expiry (docs/spec/, sections 2 to 5).
package mirror

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/obs"
)

// Errors callers match on.
var (
	// ErrNotExist is returned by Open for a repository that was never
	// created.
	ErrNotExist = errors.New("mirror: repository does not exist")
	// ErrReadOnly is returned by every mutating operation of a read-only
	// store: this process is not the single writer.
	ErrReadOnly = errors.New("mirror: store is read-only (this process is not the writer)")
)

// repoConfig is written into every new repository (docs/spec/02-data-layout.md).
var repoConfig = [][2]string{
	{"core.logAllRefUpdates", "false"},
	{"gc.auto", "0"},
	{"maintenance.auto", "false"},
	{"gc.pruneExpire", "never"},
	{"core.fsync", "committed,reference"},
	{"fetch.unpackLimit", "1"},
	{"uploadpack.hideRefs", "refs/ghmirror/incoming"},
	{"uploadpack.allowReachableSHA1InWant", "true"},
	{"uploadpack.allowFilter", "true"},
}

// Options configures a Store.
type Options struct {
	// Root is the directory holding <id>.git (the data dir's repos/).
	Root string
	// Git runs every git command.
	Git *gitx.Runner
	// Lock is the held single-writer lock of the data directory Root
	// belongs to. A store without one is read-only: every operation that
	// changes a repository fails with ErrReadOnly. There is no other way
	// to get a writable store, and the store keeps the lock alive.
	Lock *datadir.Lock
	// Clock supplies observation times; the wall clock when nil.
	Clock   clock.Clock
	Logger  *slog.Logger
	Metrics *obs.Metrics
}

// Store is the set of repositories under one root directory. It hands out
// one *Repo per ID, so a repository's mutex is shared by every caller.
type Store struct {
	root string
	// lock is nil for a read-only store.
	lock    *datadir.Lock
	git     *gitx.Runner
	clock   clock.Clock
	log     *slog.Logger
	metrics *obs.Metrics

	mu    sync.Mutex
	repos map[int64]*Repo
}

// NewStore returns a Store over an existing root directory.
func NewStore(opts Options) (*Store, error) {
	if opts.Git == nil {
		return nil, errors.New("mirror: Options.Git is required")
	}
	info, err := os.Stat(opts.Root)
	if err != nil {
		return nil, fmt.Errorf("mirror: repository root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("mirror: repository root %s is not a directory", opts.Root)
	}
	if k := opts.Lock; k != nil {
		if !k.Held() {
			return nil, errors.New("mirror: the writer lock has been released")
		}
		if k.Layout().Repos != filepath.Clean(opts.Root) {
			return nil, fmt.Errorf("mirror: the writer lock is for %s, not for %s", k.Layout().Repos, opts.Root)
		}
	}
	s := &Store{
		root:    filepath.Clean(opts.Root),
		lock:    opts.Lock,
		git:     opts.Git,
		clock:   opts.Clock,
		log:     opts.Logger,
		metrics: opts.Metrics,
		repos:   map[int64]*Repo{},
	}
	if s.clock == nil {
		s.clock = clock.System{}
	}
	if s.log == nil {
		s.log = obs.Discard()
	}
	if s.metrics == nil {
		s.metrics = obs.NewMetrics()
	}
	return s, nil
}

// ReadOnly reports whether the store refuses to change repositories: it
// was built without the writer lock, or the lock has since been released.
func (s *Store) ReadOnly() bool { return s.lock == nil || !s.lock.Held() }

func (s *Store) path(id int64) string {
	return filepath.Join(s.root, strconv.FormatInt(id, 10)+".git")
}

// Open returns the repository with the given ID, or ErrNotExist.
func (s *Store) Open(id int64) (*Repo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.openLocked(id)
}

func (s *Store) openLocked(id int64) (*Repo, error) {
	if r, ok := s.repos[id]; ok {
		return r, nil
	}
	if id <= 0 {
		return nil, fmt.Errorf("mirror: invalid repository ID %d", id)
	}
	dir := s.path(id)
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %d", ErrNotExist, id)
		}
		return nil, fmt.Errorf("mirror: open repository %d: %w", id, err)
	}
	r := &Repo{id: id, dir: dir, store: s, sem: make(chan struct{}, 1)}
	s.repos[id] = r
	return r, nil
}

// Init creates the repository if it does not exist and returns it. The
// repository is built as <id>.git.tmp and renamed into place, so a crash
// never leaves a half-initialised <id>.git.
func (s *Store) Init(ctx context.Context, id int64) (*Repo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.openLocked(id)
	if err == nil {
		return r, nil
	}
	if !errors.Is(err, ErrNotExist) {
		return nil, err
	}
	if s.ReadOnly() {
		return nil, ErrReadOnly
	}
	dir := s.path(id)
	tmp := dir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return nil, fmt.Errorf("mirror: clear %s: %w", tmp, err)
	}
	if _, err := s.git.Run(ctx, gitx.Cmd{Args: []string{
		"init", "--quiet", "--bare", "--initial-branch=main", "--ref-format=files",
		"--object-format=sha1", "--template=", "--end-of-options", tmp,
	}}); err != nil {
		return nil, fmt.Errorf("mirror: init repository %d: %w", id, err)
	}
	for _, kv := range repoConfig {
		if _, err := s.git.Run(ctx, gitx.Cmd{Dir: tmp, Args: []string{"config", "set", "--local", kv[0], kv[1]}}); err != nil {
			return nil, fmt.Errorf("mirror: configure repository %d: %w", id, err)
		}
	}
	if err := syncDir(tmp); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return nil, fmt.Errorf("mirror: publish repository %d: %w", id, err)
	}
	if err := syncDir(s.root); err != nil {
		return nil, err
	}
	return s.openLocked(id)
}

// IDs lists the repositories present on disk, sorted. Discovery uses it to
// re-adopt repositories after the state DB was lost.
func (s *Store) IDs() ([]int64, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return nil, fmt.Errorf("mirror: list repositories: %w", err)
	}
	var ids []int64
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".git")
		if !ok || !e.IsDir() {
			continue
		}
		id, err := strconv.ParseInt(name, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != name {
			continue
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids, nil
}

// SweepTmp removes leftover <id>.git.tmp directories from interrupted
// creations and removals. Only the single writer may call it.
func (s *Store) SweepTmp() (int, error) {
	if s.ReadOnly() {
		return 0, ErrReadOnly
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return 0, fmt.Errorf("mirror: list repositories: %w", err)
	}
	removed := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".git.tmp") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.root, e.Name())); err != nil {
			return removed, fmt.Errorf("mirror: remove %s: %w", e.Name(), err)
		}
		removed++
	}
	s.metrics.RecoveredFiles.WithLabelValues("repo_tmp").Add(float64(removed))
	return removed, nil
}

// Remove deletes a repository and all its history. Retention calls it for
// repositories orphaned longer than the window. The directory is renamed to
// <id>.git.tmp first, so an interrupted removal is finished by SweepTmp.
func (s *Store) Remove(ctx context.Context, id int64) error {
	if s.ReadOnly() {
		return ErrReadOnly
	}
	r, err := s.Open(id)
	if err != nil {
		if errors.Is(err, ErrNotExist) {
			return nil
		}
		return err
	}
	unlock, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	tmp := r.dir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return fmt.Errorf("mirror: clear %s: %w", tmp, err)
	}
	if err := os.Rename(r.dir, tmp); err != nil {
		return fmt.Errorf("mirror: retire repository %d: %w", id, err)
	}
	delete(s.repos, id)
	// Anyone still holding this handle must not touch the directory that a
	// later Init of the same ID creates: that repository has its own mutex.
	r.removed = true
	if err := os.RemoveAll(tmp); err != nil {
		return fmt.Errorf("mirror: remove repository %d: %w", id, err)
	}
	return syncDir(s.root)
}

// RecoverAll is the startup pass of docs/spec/03-sync.md: sweep leftover
// temporary repositories, then recover every repository. It keeps going
// after a failure and returns all errors joined.
func (s *Store) RecoverAll(ctx context.Context) error {
	if _, err := s.SweepTmp(); err != nil {
		return err
	}
	ids, err := s.IDs()
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		r, err := s.Open(id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := r.Recover(ctx); err != nil {
			errs = append(errs, fmt.Errorf("recover repository %d: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// syncDir fsyncs a directory so a rename or creation inside it is durable.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: dir is built from the data dir and a numeric ID
	if err != nil {
		return fmt.Errorf("mirror: open %s for sync: %w", dir, err)
	}
	if err := d.Sync(); err != nil {
		_ = d.Close()
		return fmt.Errorf("mirror: sync %s: %w", dir, err)
	}
	if err := d.Close(); err != nil {
		return fmt.Errorf("mirror: close %s: %w", dir, err)
	}
	return nil
}
