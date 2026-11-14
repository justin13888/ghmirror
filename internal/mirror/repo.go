package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// Timeouts by kind of work. Local plumbing uses gitx.DefaultTimeout.
const (
	lsRemoteTimeout = 2 * time.Minute
	fetchTimeout    = 2 * time.Hour
	repackTimeout   = 6 * time.Hour
)

// Repo is one bare mirror repository. Methods that change it (Sync,
// Maintain, ExpireArchive, Recover) hold its mutex; read methods do not.
type Repo struct {
	id    int64
	dir   string
	store *Store
	// sem is the per-repository mutex; a channel so waiting honours ctx.
	sem chan struct{}
	// removed is set, under the mutex, when the store deletes the
	// repository; the handle is dead from then on.
	removed bool
	// dirty is set, under the mutex, when a mutating operation failed. A
	// failure may mean a git child was killed and left lock or temporary
	// files; the next mutating operation sweeps them before it starts.
	dirty bool
	// hook is a test seam: when non-nil it runs between sync steps, and an
	// error from it aborts the sync right there, as a crash would.
	hook func(Step) error

	cacheMu sync.Mutex
	tip     *logTip
}

// ID returns the GitHub repository ID.
func (r *Repo) ID() int64 { return r.id }

// Path returns the repository directory.
func (r *Repo) Path() string { return r.dir }

// lock takes the repository mutex for a mutating operation. It is the one
// gate every writer passes, so it is also where a read-only store refuses.
func (r *Repo) lock(ctx context.Context) (func(), error) {
	if r.store.ReadOnly() {
		return nil, ErrReadOnly
	}
	select {
	case r.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("mirror: waiting for repository %d: %w", r.id, ctx.Err())
	}
	if r.removed {
		<-r.sem
		return nil, fmt.Errorf("%w: %d was removed", ErrNotExist, r.id)
	}
	return func() { <-r.sem }, nil
}

// mutate runs one mutating operation under the repository mutex. Whenever
// the previous one failed, stale lock and temporary files are swept first:
// every git child of ours on this repository runs under this mutex and has
// exited (gitx waits for the kill), so whatever is there is stale. Without
// this a single killed fetch would block the repository until a restart.
func (r *Repo) mutate(ctx context.Context, fn func() error) error {
	unlock, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if r.dirty {
		locks, tmp, err := r.sweep()
		r.countSwept(locks, tmp)
		if err != nil {
			return fmt.Errorf("mirror: repository %d: %w", r.id, err)
		}
		r.dirty = false
	}
	if err := fn(); err != nil {
		r.dirty = true
		return err
	}
	return nil
}

func (r *Repo) countSwept(locks, tmp int) {
	r.store.metrics.RecoveredFiles.WithLabelValues("lock").Add(float64(locks))
	r.store.metrics.RecoveredFiles.WithLabelValues("tmp").Add(float64(tmp))
}

// git runs a command in the repository and returns its stdout.
func (r *Repo) git(ctx context.Context, args ...string) ([]byte, error) {
	res, err := r.store.git.Run(ctx, gitx.Cmd{Dir: r.dir, Args: args})
	return res.Stdout, err
}

// gitInput is git with stdin.
func (r *Repo) gitInput(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	res, err := r.store.git.Run(ctx, gitx.Cmd{Dir: r.dir, Args: args, Stdin: bytes.NewReader(stdin)})
	return res.Stdout, err
}

// archiveRef is a parsed refs/ghmirror/archive/<ts>/{heads,tags}/<name>.
type archiveRef struct {
	Ref string
	TS  int64
	// Name is the live ref the tip was archived from.
	Name string
	OID  string
}

// parseArchiveRef splits an archive ref name; ok is false for anything that
// does not have the exact shape ghmirror writes.
func parseArchiveRef(ref, oid string) (archiveRef, bool) {
	rest, ok := strings.CutPrefix(ref, archivePrefix)
	if !ok {
		return archiveRef{}, false
	}
	tsText, name, ok := strings.Cut(rest, "/")
	if !ok {
		return archiveRef{}, false
	}
	ts, err := strconv.ParseInt(tsText, 10, 64)
	if err != nil || ts < 0 || strconv.FormatInt(ts, 10) != tsText {
		return archiveRef{}, false
	}
	live := "refs/" + name
	if !isLive(live) || live == headsPrefix || live == tagsPrefix {
		return archiveRef{}, false
	}
	return archiveRef{Ref: ref, TS: ts, Name: live, OID: oid}, true
}

func archiveRefName(ts int64, live string) string {
	return archivePrefix + strconv.FormatInt(ts, 10) + "/" + strings.TrimPrefix(live, "refs/")
}

// refState is everything ghmirror keeps in refs, read in one pass.
type refState struct {
	// head is the raw target of HEAD, even when the branch does not exist.
	head string
	// live holds refs/heads/* and refs/tags/*.
	live map[string]string
	// staged holds refs/ghmirror/incoming/*, keyed by the live name.
	staged   map[string]string
	archives []archiveRef
	// logTip is the snapshot log's tip commit, or "".
	logTip string
}

// liveMap is the map a snapshot records: HEAD only when it resolves.
func (s *refState) liveMap() RefMap {
	m := RefMap{Refs: s.live}
	if _, ok := s.live[s.head]; ok {
		m.Head = s.head
	}
	return m
}

func (s *refState) maxArchiveTS() int64 {
	var ts int64
	for _, a := range s.archives {
		ts = max(ts, a.TS)
	}
	return ts
}

func (r *Repo) readState(ctx context.Context) (*refState, error) {
	out, err := r.git(ctx, "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return nil, fmt.Errorf("list refs: %w", err)
	}
	st := &refState{live: map[string]string{}, staged: map[string]string{}}
	for line := range strings.SplitSeq(string(out), "\n") {
		oid, name, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		switch {
		case isLive(name):
			st.live[name] = oid
		case name == logRef:
			st.logTip = oid
		case strings.HasPrefix(name, incomingPrefix):
			if live := "refs/" + strings.TrimPrefix(name, incomingPrefix); isLive(live) {
				st.staged[live] = oid
			}
		case strings.HasPrefix(name, archivePrefix):
			if a, ok := parseArchiveRef(name, oid); ok {
				st.archives = append(st.archives, a)
			}
		}
	}
	head, err := r.git(ctx, "symbolic-ref", "--quiet", "HEAD")
	switch {
	case err == nil:
		st.head = strings.TrimSpace(string(head))
	case gitx.ExitCode(err) != 1: // 1: HEAD is detached, which we treat as unset
		return nil, fmt.Errorf("read HEAD: %w", err)
	}
	return st, nil
}

// Live returns the repository's current live ref map.
func (r *Repo) Live(ctx context.Context) (RefMap, error) {
	st, err := r.readState(ctx)
	if err != nil {
		return RefMap{}, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	return st.liveMap(), nil
}

// ArchiveRef is a tip upstream overwrote or deleted, kept under
// refs/ghmirror/archive/ until retention expires it.
type ArchiveRef struct {
	// Ref is the full archive ref name, fetchable by clients.
	Ref string
	// Name is the live ref the tip was archived from.
	Name string
	// OID is the archived tip.
	OID string
	// Time is when the tip was archived.
	Time time.Time
}

// Archives lists the archive refs, oldest first.
func (r *Repo) Archives(ctx context.Context) ([]ArchiveRef, error) {
	st, err := r.readState(ctx)
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	out := make([]ArchiveRef, 0, len(st.archives))
	for _, a := range st.archives {
		out = append(out, ArchiveRef{Ref: a.Ref, Name: a.Name, OID: a.OID, Time: time.Unix(a.TS, 0).UTC()})
	}
	sortArchives(out)
	return out, nil
}

// Size returns the disk space the repository occupies, in bytes.
func (r *Repo) Size() (int64, error) {
	var total int64
	err := filepath.WalkDir(r.dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // git removed it while we walked
			}
			return err
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			total += st.Blocks * 512
		} else {
			total += info.Size()
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("mirror: size of repository %d: %w", r.id, err)
	}
	return total, nil
}
