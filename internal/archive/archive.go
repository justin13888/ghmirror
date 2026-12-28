// Package archive keeps the issues, pull requests and releases of the
// mirrored repositories, with every version seen within the retention window
// (docs/spec/13-archive.md): reading them from the GitHub API, their files,
// and removing what has expired.
package archive

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// Interval is the minimum time between two reads of one kind from one
	// repository.
	Interval = time.Hour
	// FullInterval is the time between two reads of whole listings, which is
	// how deletions are found.
	FullInterval = 24 * time.Hour
	// overlap is how far a read goes back beyond the last one: the clock here
	// and the one upstream may differ, and its listings lag behind.
	overlap = time.Hour
	// settled is how old a change must be when it is fetched to be sure that
	// there is no other in the same second, or not yet visible.
	settled = 2 * time.Minute
	// maxFailures ends a read in which so many items could not be fetched.
	maxFailures = 10
	// maxError bounds an error kept in the state DB.
	maxError = 500
)

// errOff ends a read of issues or pull requests that the repository has turned
// off. It is no failure.
var errOff = errors.New("archive: turned off upstream")

// ErrNoRoom means that storing more would take the volume below its minimum.
var ErrNoRoom = errors.New("archive: not enough free space on the volume")

// Options configures an Archive. State, Dir and GitHub are required.
type Options struct {
	State  *state.Store
	Dir    *Dir
	GitHub *github.Client
	// Kinds are the kinds to read.
	Kinds []state.ArchiveKind
	// Room reports whether so many more bytes fit on the volume.
	Room    func(n uint64) bool
	Clock   clock.Clock
	Logger  *slog.Logger
	Metrics *obs.Metrics
}

// Archive reads, stores and expires. Only the writer has one.
type Archive struct {
	state   *state.Store
	dir     *Dir
	gh      *github.Client
	kinds   []state.ArchiveKind
	room    func(n uint64) bool
	clock   clock.Clock
	log     *slog.Logger
	metrics *obs.Metrics
	// mu is held while a file and its row change together.
	mu sync.Mutex
}

// New validates the options and returns an Archive.
func New(opts Options) (*Archive, error) {
	if opts.State == nil || opts.Dir == nil || opts.GitHub == nil {
		return nil, errors.New("archive: Options.State, Dir and GitHub are required")
	}
	a := &Archive{
		state: opts.State, dir: opts.Dir, gh: opts.GitHub, kinds: opts.Kinds, room: opts.Room,
		clock: opts.Clock, log: opts.Logger, metrics: opts.Metrics,
	}
	if a.room == nil {
		a.room = func(uint64) bool { return true }
	}
	if a.clock == nil {
		a.clock = clock.System{}
	}
	if a.log == nil {
		a.log = obs.Discard()
	}
	if a.metrics == nil {
		a.metrics = obs.NewMetrics()
	}
	return a, nil
}

// Due reports whether any kind of a repository should be read now.
func (a *Archive) Due(ctx context.Context, repoID int64) (bool, error) {
	due, err := a.due(ctx, repoID)
	return len(due) > 0, err
}

func (a *Archive) due(ctx context.Context, repoID int64) ([]state.ArchiveSync, error) {
	if len(a.kinds) == 0 {
		return nil, nil
	}
	known, err := a.state.ArchiveSyncs(ctx, repoID)
	if err != nil {
		return nil, err
	}
	now := a.clock.Now()
	var out []state.ArchiveSync
	for _, kind := range a.kinds {
		last := state.ArchiveSync{Kind: kind}
		for _, k := range known {
			if k.Kind == kind {
				last = k
			}
		}
		if elapsed(last.AttemptedAt, now, Interval) {
			out = append(out, last)
		}
	}
	return out, nil
}

// elapsed reports whether d has passed since at, which is also so when there
// was no such time or the clock has been set back since.
func elapsed(at, now time.Time, d time.Duration) bool {
	return at.IsZero() || now.Before(at) || now.Sub(at) >= d
}

// Sync reads every kind of a repository that is due. A kind that fails does
// not keep the others from being read; its error is recorded, and it is tried
// again when it is next due. While GitHub limits the rate, nothing is
// recorded: the next call goes on, and what is stored is not fetched again.
func (a *Archive) Sync(ctx context.Context, repoID int64, ref github.RepoRef) error {
	due, err := a.due(ctx, repoID)
	if err != nil {
		return err
	}
	if known, err := a.state.ArchiveSyncs(ctx, repoID); err != nil {
		return err
	} else if len(known) == 0 {
		if err := a.adopt(ctx, repoID); err != nil {
			return err
		}
	}
	var errs []error
	for _, last := range due {
		now := a.clock.Now()
		full := elapsed(last.FullAt, now, FullInterval)
		r := &reader{Archive: a, repoID: repoID, ref: ref, kind: last.Kind, full: full}
		if !full {
			r.since = last.SyncedAt.Add(-overlap)
		}
		err := r.read(ctx)
		var limited *github.RateLimitError
		if ctx.Err() != nil || errors.As(err, &limited) {
			a.metrics.ArchiveSyncs.WithLabelValues(string(last.Kind), "canceled").Inc()
			return errors.Join(append(errs, err)...)
		}
		outcome := "ok"
		last.AttemptedAt, last.LastError = now, ""
		if err == nil {
			last.SyncedAt = now
			if full {
				last.FullAt = now
			}
		} else {
			outcome, last.LastError = "error", shorten(explain(last.Kind, err))
			errs = append(errs, fmt.Errorf("%s: %w", last.Kind, err))
		}
		a.metrics.ArchiveSyncs.WithLabelValues(string(last.Kind), outcome).Inc()
		if err := a.state.RecordArchiveSync(ctx, repoID, last); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// permission is what the App needs to read a kind.
var permission = map[state.ArchiveKind]string{
	state.ArchiveIssue: "Issues", state.ArchivePull: "Pull requests", state.ArchiveRelease: "Contents",
}

func explain(kind state.ArchiveKind, err error) string {
	var api *github.APIError
	if errors.As(err, &api) && api.Status == http.StatusForbidden {
		return fmt.Sprintf("the App may lack the permission %q: %v", permission[kind], err)
	}
	return err.Error()
}

func shorten(s string) string {
	if len(s) <= maxError {
		return s
	}
	return s[:maxError] + "..."
}

// reader is one read of one kind from one repository.
type reader struct {
	*Archive
	repoID int64
	ref    github.RepoRef
	kind   state.ArchiveKind
	// full reads whole listings; else they are read back to since.
	full  bool
	since time.Time

	failures int
	failed   error
}

func (r *reader) read(ctx context.Context) error {
	var err error
	if r.kind == state.ArchiveRelease {
		err = r.releases(ctx)
	} else {
		err = r.threads(ctx)
	}
	if errors.Is(err, errOff) {
		r.log.DebugContext(ctx, "archive: turned off upstream", "repo_id", r.repoID, "kind", string(r.kind))
		err = nil
	}
	return errors.Join(err, r.failed)
}

// tolerate notes that one item failed and returns nil when the read can go on
// with the others.
func (r *reader) tolerate(ctx context.Context, what string, err error) error {
	var limited *github.RateLimitError
	if err == nil || ctx.Err() != nil || errors.As(err, &limited) || errors.Is(err, ErrNoRoom) {
		return err
	}
	r.failures++
	if r.failures == maxFailures {
		return fmt.Errorf("%s: %w; given up after %d failures", what, err, maxFailures)
	}
	if r.failed == nil {
		r.failed = fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// put stores a document as the newest version unless it says the same as the
// last one, and records the item either way.
func (r *reader) put(ctx context.Context, doc *Document) error {
	if !r.room(0) {
		return ErrNoRoom
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.clock.Now()
	doc.Format, doc.Kind, doc.RepoID, doc.FetchedAt = Format, r.kind, r.repoID, now.UTC().Truncate(time.Second)
	item := itemOf(doc)
	item.FetchedAt = now
	last, err := r.state.ArchiveItem(ctx, r.repoID, r.kind, item.Number)
	switch {
	case errors.Is(err, state.ErrNotFound):
	case err != nil:
		return err
	default:
		item.Version = last.Version
		// One that cannot be read is replaced by a new version.
		if old, err := r.dir.Read(r.repoID, r.kind, item.Number, last.Version); err == nil && same(old, doc) {
			return r.state.PutArchiveItem(ctx, r.repoID, item, 0)
		}
	}
	item.Version++
	size, err := r.dir.write(doc, item.Number, item.Version)
	if err != nil {
		return err
	}
	if err := r.state.PutArchiveItem(ctx, r.repoID, item, size); err != nil {
		return err
	}
	r.metrics.ArchiveVersions.WithLabelValues(string(r.kind)).Inc()
	return nil
}

// deleted notes that an item is gone upstream. In a repository that was
// renamed during the read, is not readable any more or has turned the kind
// off, everything looks gone: that ends the read instead.
func (r *reader) deleted(ctx context.Context, number int64) error {
	now, err := r.gh.Features(ctx, r.ref)
	switch {
	case err != nil:
		return fmt.Errorf("%s %d is not there, nor is the repository: %w", r.kind, number, err)
	case now.ID != r.repoID:
		return fmt.Errorf("%s %d is not there: %s is another repository now", r.kind, number, r.ref.FullName)
	case r.kind == state.ArchiveIssue && !now.Issues, r.kind == state.ArchivePull && !now.Pulls:
		return errOff
	}
	r.log.InfoContext(ctx, "archive: gone upstream", "repo_id", r.repoID, "kind", string(r.kind), "number", number)
	return r.state.SetArchiveDeleted(ctx, r.repoID, r.kind, number, r.clock.Now())
}
