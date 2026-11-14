//go:build unix

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/config"
	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
)

// reader is a data directory opened for reading only: no writer lock, a
// state DB opened read-only and a mirror store that refuses every mutation.
// It works next to a running `serve` and on a directory it cannot write to,
// and needs nothing but GHM_DATA_DIR. It never changes a repository or the
// state DB; the one thing that can appear is SQLite's transient
// state.db-wal/-shm pair, when it is missing and the directory is writable
// (state.OpenReadOnly says how every other case is read).
type reader struct {
	// state is nil when the data directory has no state DB (it was deleted
	// or not backed up): repositories are then addressed by ID only.
	state   *state.Store
	mirrors *mirror.Store
	// repos is the directory of the mirrors, for messages.
	repos string
	// scratch is HOME and TMPDIR of the git children, outside the data
	// directory: a reader must work where it cannot write (a read-only
	// mount of a backup, another user's volume) and leave nothing behind.
	scratch string
}

func (a *App) openReader(ctx context.Context) (*reader, error) {
	cfg, err := config.LoadScope(config.ScopeLocal, a.environ, a.readFile)
	if err != nil {
		return nil, err
	}
	// Paths, not Prepare: a reader creates nothing.
	layout := datadir.Paths(cfg.DataDir)
	r := &reader{repos: layout.Repos}
	switch _, err := os.Stat(layout.StateDB); {
	case err == nil:
		if r.state, err = state.OpenReadOnly(ctx, layout.StateDB); err != nil {
			return nil, err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("data directory: %w", err)
	default:
		// No state DB. It holds no history (docs/spec/06-state.md): the
		// repositories, if they are there, can still be read by ID.
		if info, err := os.Stat(layout.Repos); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("%s is not a ghmirror data directory (no %s); set GHM_DATA_DIR", cfg.DataDir, layout.StateDB)
		}
	}
	if r.scratch, err = os.MkdirTemp("", "ghmirror-read-*"); err != nil {
		r.close()
		return nil, err
	}
	log := obs.NewLogger(a.stderr, cfg.LogLevel)
	git, err := gitx.New(gitx.Options{Home: r.scratch, TmpDir: r.scratch, Logger: log})
	if err != nil {
		r.close()
		return nil, err
	}
	// No Lock: the store is read-only by construction.
	if r.mirrors, err = mirror.NewStore(mirror.Options{Root: layout.Repos, Git: git, Logger: log}); err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}

func (r *reader) close() {
	if r.state != nil {
		_ = r.state.Close()
	}
	if r.scratch != "" {
		_ = os.RemoveAll(r.scratch)
	}
}

// repo resolves a repository reference and opens its mirror. The reference
// is what the web interface takes ("owner/name" or "owner/name~<id>"), or
// "~<id>" alone. Without a state DB only the ID of the last two is used.
func (r *reader) repo(ctx context.Context, ref string) (state.Repo, *mirror.Repo, error) {
	unknown := fmt.Errorf("unknown repository %q", printable(ref))
	row, err := r.resolve(ctx, ref)
	if errors.Is(err, state.ErrNotFound) {
		return state.Repo{}, nil, unknown
	}
	if err != nil {
		return state.Repo{}, nil, err
	}
	m, err := r.mirrors.Open(row.ID)
	if errors.Is(err, mirror.ErrNotExist) {
		return state.Repo{}, nil, fmt.Errorf("repository %s (id %d, status %s) has no mirror on disk", row.FullName, row.ID, row.Status)
	}
	if err != nil {
		return state.Repo{}, nil, err
	}
	return row, m, nil
}

func (r *reader) resolve(ctx context.Context, ref string) (state.Repo, error) {
	name, idText, hasID := strings.Cut(ref, "~")
	var id int64
	if hasID {
		var err error
		if id, err = strconv.ParseInt(idText, 10, 64); err != nil || id <= 0 || strconv.FormatInt(id, 10) != idText {
			return state.Repo{}, state.ErrNotFound
		}
	}
	switch {
	case r.state == nil && !hasID:
		return state.Repo{}, fmt.Errorf("this data directory has no state DB, so the name %q cannot be resolved: name the repository by its GitHub ID, as ~<id> (its mirror is %s), or start `ghmirror serve` on the directory once to rebuild the state DB",
			printable(ref), filepath.Join(r.repos, "<id>.git"))
	case r.state == nil:
		return state.Repo{ID: id, FullName: "~" + idText, Status: "unknown"}, nil
	case name == "" && hasID:
		return r.state.GetRepo(ctx, id)
	}
	return r.state.Resolve(ctx, ref)
}

// snapshotError words the errors of the snapshot queries for a person.
func snapshotError(err error, repo state.Repo, at time.Time) error {
	when := at.UTC().Format(time.RFC3339)
	switch {
	case errors.Is(err, mirror.ErrBeforeFirstSnapshot):
		return fmt.Errorf("%s has no snapshot at or before %s: that is before it was first mirrored", repo.FullName, when)
	case errors.Is(err, mirror.ErrSnapshotExpired):
		return fmt.Errorf("the snapshot of %s at %s has expired: retention removed objects it refers to", repo.FullName, when)
	case errors.Is(err, mirror.ErrEmptySnapshot):
		return fmt.Errorf("%s had no refs at %s: there is nothing to bundle", repo.FullName, when)
	}
	return err
}

// refsAt prints the ref map of a repository as it was at a time, in the
// format of a snapshot's `refs` file: an optional "HEAD <refname>" line, then
// "<sha> <refname>" lines sorted by ref name. The snapshot it comes from is
// named on stderr.
func (a *App) refsAt(ctx context.Context, args []string) error {
	const cmd = "refs-at"
	positional, err := parse(a.flagSet(cmd), args)
	if err != nil {
		return err
	}
	if len(positional) != 2 {
		return usagef(cmd, "want exactly <repo> and <RFC3339>, got %d argument(s)", len(positional))
	}
	at, err := parseTime(cmd, "time", positional[1])
	if err != nil {
		return err
	}
	r, err := a.openReader(ctx)
	if err != nil {
		return err
	}
	defer r.close()
	row, m, err := r.repo(ctx, positional[0])
	if err != nil {
		return err
	}
	refs, snap, err := m.RefsAt(ctx, at)
	if err != nil {
		return snapshotError(err, row, at)
	}
	if _, err := a.stdout.Write(refs.Encode()); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	note := ""
	if snap.Expired {
		// The map is still exact; only its objects are (partly) gone.
		note = " (expired: retention removed objects it refers to; it cannot be exported)"
	}
	_, _ = fmt.Fprintf(a.stderr, "%s (id %d): snapshot %s observed %s%s\n",
		row.FullName, row.ID, snap.Commit, snap.Time.UTC().Format(time.RFC3339), note)
	return nil
}

// export streams a git bundle of the ref map at a time to stdout.
func (a *App) export(ctx context.Context, args []string) error {
	const cmd = "export"
	fs := a.flagSet(cmd)
	atFlag := fs.String("at", "", "")
	positional, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return usagef(cmd, "want exactly one <repo>, got %d argument(s)", len(positional))
	}
	if *atFlag == "" {
		return usagef(cmd, "--at <RFC3339> is required")
	}
	at, err := parseTime(cmd, "--at", *atFlag)
	if err != nil {
		return err
	}
	if a.isTerminal(a.stdout) {
		return usagef(cmd, "refusing to write a binary bundle to a terminal; redirect stdout to a file")
	}
	r, err := a.openReader(ctx)
	if err != nil {
		return err
	}
	defer r.close()
	row, m, err := r.repo(ctx, positional[0])
	if err != nil {
		return err
	}
	// Bundle writes nothing when the snapshot cannot be bundled, so those
	// errors leave stdout empty; a later failure leaves a truncated bundle
	// and a non-zero exit.
	if err := m.Bundle(ctx, a.stdout, at); err != nil {
		return snapshotError(err, row, at)
	}
	return nil
}

// isTerminal reports whether w is a terminal: a character device other than
// the null device. (The standard library has no isatty; this needs no
// dependency and errs towards writing when unsure.)
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	if null, err := os.Stat(os.DevNull); err == nil && os.SameFile(info, null) {
		return false
	}
	return true
}
