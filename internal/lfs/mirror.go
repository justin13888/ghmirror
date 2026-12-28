package lfs

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// minBackoff and maxBackoff bound the delay after a failure, of one
	// object or of everything a repository needs.
	minBackoff = time.Minute
	maxBackoff = time.Hour
	// defaultStall is how long a download may go without a byte.
	defaultStall = 2 * time.Minute
)

// Guard tells whether the volume of the objects has room for n more bytes.
type Guard interface{ Room(n uint64) bool }

// Options configures a Mirror. State, Mirrors, Storage and Guard are
// required.
type Options struct {
	State   *state.Store
	Mirrors *mirror.Store
	Storage Storage
	Guard   Guard
	// MaxObject and MaxTotal cap one object and all stored ones together,
	// in bytes; zero is no cap.
	MaxObject int64
	MaxTotal  int64
	// HTTP talks to upstream; a client with timeouts when nil.
	HTTP *http.Client
	// Stall overrides how long a download may go without a byte.
	Stall   time.Duration
	Clock   clock.Clock
	Rand    func() float64
	Logger  *slog.Logger
	Metrics *obs.Metrics
}

// Mirror fetches, stores and removes objects. Only the single writer has
// one. It is safe for concurrent use.
type Mirror struct {
	state     *state.Store
	mirrors   *mirror.Store
	storage   Storage
	guard     Guard
	maxObject int64
	maxTotal  int64
	client    *client
	clock     clock.Clock
	rand      func() float64
	log       *slog.Logger
	metrics   *obs.Metrics

	// stored is held for reading while an object is stored and recorded, and
	// for writing while one is found unreferenced and removed: so none is
	// recorded as stored while its file is being removed.
	stored sync.RWMutex

	mu sync.Mutex
	// repos serialises the work on one repository.
	repos map[int64]*sync.Mutex
	// fetching holds the objects being fetched, for any repository.
	fetching map[string]bool
	// used is the size of everything stored, reserved of what is being
	// fetched.
	used, reserved int64
}

// New validates the options and returns a Mirror. Call Recover before
// anything else.
func New(opts Options) (*Mirror, error) {
	if opts.State == nil || opts.Mirrors == nil || opts.Storage == nil || opts.Guard == nil {
		return nil, errors.New("lfs: Options.State, Mirrors, Storage and Guard are required")
	}
	m := &Mirror{
		state: opts.State, mirrors: opts.Mirrors, storage: opts.Storage, guard: opts.Guard,
		maxObject: opts.MaxObject, maxTotal: opts.MaxTotal,
		clock: opts.Clock, rand: opts.Rand, log: opts.Logger, metrics: opts.Metrics,
		repos: map[int64]*sync.Mutex{}, fetching: map[string]bool{},
	}
	if opts.Stall <= 0 {
		opts.Stall = defaultStall
	}
	m.client = newClient(opts.HTTP, opts.Stall)
	if m.clock == nil {
		m.clock = clock.System{}
	}
	if m.rand == nil {
		m.rand = rand.Float64
	}
	if m.log == nil {
		m.log = obs.Discard()
	}
	if m.metrics == nil {
		m.metrics = obs.NewMetrics()
	}
	return m, nil
}

// Recover makes the state DB say what is really stored: an object whose file
// is gone (a new directory, a restored backup) is wanted again, and one that
// is there without a record (a rebuilt state DB) gets it back. It also
// removes what interrupted downloads left behind.
func (m *Mirror) Recover(ctx context.Context) error {
	if err := m.storage.Clean(ctx); err != nil {
		return err
	}
	recorded, err := m.state.LFSObjects(ctx)
	if err != nil {
		return err
	}
	if err := m.storage.Each(ctx, func(o state.LFSObject) error {
		size, ok := recorded[o.OID]
		if ok && size != o.Size {
			return nil // damaged: forgotten below, then fetched over
		}
		delete(recorded, o.OID)
		if ok {
			return nil
		}
		// Only a verified object is ever put there, so the state DB is what
		// was lost.
		_, err := m.state.RecordLFSStored(ctx, o, m.clock.Now())
		return err
	}); err != nil {
		return err
	}
	for oid := range recorded {
		if err := m.state.ForgetLFSObject(ctx, oid); err != nil {
			return err
		}
	}
	if len(recorded) > 0 {
		m.log.WarnContext(ctx, "lfs: stored objects are gone and will be fetched again", "objects", len(recorded))
	}
	return m.report(ctx)
}

// report refreshes the figures that describe the whole store.
func (m *Mirror) report(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	sum, err := m.state.LFSTotals(ctx)
	if err != nil {
		return err
	}
	m.used = sum.Bytes
	m.metrics.LFSObjects.Set(float64(sum.Objects))
	m.metrics.LFSBytes.Set(float64(sum.Bytes))
	for _, p := range state.LFSProblems() {
		m.metrics.LFSMissing.WithLabelValues(string(p)).Set(float64(sum.Missing[p]))
	}
	return nil
}

// lockRepo serialises the work on one repository: its history is searched by
// one goroutine at a time.
func (m *Mirror) lockRepo(id int64) (unlock func()) {
	m.mu.Lock()
	l, ok := m.repos[id]
	if !ok {
		l = &sync.Mutex{}
		m.repos[id] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Remote is where and as whom to fetch a repository's objects.
type Remote struct {
	// URL is the git remote, without credentials.
	URL string
	// Credentials returns what to authenticate with. After a refusal it is
	// called again with the refused ones, for new ones.
	Credentials func(ctx context.Context, stale *gitx.Credentials) (*gitx.Credentials, error)
}

// Sync finds what the repository references and fetches what is missing of
// it. A failure is recorded and retried later with a growing delay; until
// then Sync does nothing. The error is what was recorded.
func (m *Mirror) Sync(ctx context.Context, id int64, remote Remote) error {
	row, err := m.state.LFSRepo(ctx, id)
	if err != nil {
		return err
	}
	if !due(row.NextAttemptAt, m.clock.Now()) {
		return nil
	}
	// The repository is locked for the search only: Collect must not wait
	// for a slow download.
	changed, err := m.refresh(ctx, id)
	if err == nil {
		var tried bool
		tried, err = m.fetch(ctx, id, remote)
		changed = changed || tried
	}
	if ctx.Err() != nil {
		return ctx.Err() // a shutdown, not a failure
	}
	if err == nil {
		if row.LastError != "" {
			err = m.state.RecordLFSAttempt(ctx, id, "", time.Time{})
		}
	} else {
		next := m.clock.Now().Add(m.backoff(row.FailCount+1, err))
		if rerr := m.state.RecordLFSAttempt(ctx, id, err.Error(), next); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}
	if changed {
		err = errors.Join(err, m.report(ctx))
	}
	return err
}

// due reports whether an attempt scheduled for next may be made. One further
// ahead than any delay was scheduled by a clock that has since been set back.
func due(next, now time.Time) bool {
	return next.IsZero() || !next.After(now) || next.After(now.Add(maxBackoff))
}

// backoff is the delay after the given number of consecutive failures,
// doubled per failure with the upper half random, or what upstream asked for
// if that is longer.
func (m *Mirror) backoff(failures int, err error) time.Duration {
	d := minBackoff
	for i := 1; i < failures && d < maxBackoff; i++ {
		d = min(d*2, maxBackoff)
	}
	d = d/2 + time.Duration(m.rand()*float64(d/2))
	var status *statusError
	if errors.As(err, &status) {
		d = max(d, status.retryAfter)
	}
	return d
}

// scan brings the references of a repository up to date with its refs, and
// reports whether it had to search. Only what is new since the last search is
// read, unless archived history has expired since, noticed or not: then the
// whole history is, and references only the expired part had are dropped.
func (m *Mirror) scan(ctx context.Context, id int64, row state.LFSRepo) (searched bool, err error) {
	repo, err := m.mirrors.Open(id)
	if err != nil {
		return false, err
	}
	tips, err := repo.Tips(ctx)
	if err != nil {
		return false, err
	}
	expired := row.OldestArchive != 0 && (tips.OldestArchive == 0 || tips.OldestArchive > row.OldestArchive)
	whole := row.Tips == nil || expired
	added, gone := without(tips.OIDs, row.Tips), without(row.Tips, tips.OIDs)
	if !whole && len(added) == 0 && len(gone) == 0 && tips.OldestArchive == row.OldestArchive {
		return false, nil
	}
	defer func() {
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		if ctx.Err() == nil {
			m.metrics.LFSScans.WithLabelValues(outcome).Inc()
		}
	}()
	var found []state.LFSObject
	if !whole {
		// A tip that was moved forward is still reachable, and one that was
		// discarded is in the archive. Otherwise it was archived and expired
		// since the last search (LFS was off, say), or the mirror was made
		// anew and does not even have it.
		kept, err := repo.Reaches(ctx, tips.OIDs, gone)
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		if whole = err != nil || !kept; whole {
			attrs := []any{"repo_id", id}
			if err != nil {
				// Not only an object that is gone: git may have failed.
				attrs = append(attrs, "error", err.Error())
			}
			m.log.InfoContext(ctx, "lfs: history searched before is gone; searching all of it again", attrs...)
		}
	}
	if whole {
		found, err = pointers(ctx, repo, tips.OIDs, nil)
	} else {
		found, err = pointers(ctx, repo, added, row.Tips)
	}
	if err != nil {
		return true, err
	}
	scan := state.LFSRepo{Tips: tips.OIDs, OldestArchive: tips.OldestArchive}
	return true, m.state.RecordLFSScan(ctx, id, scan, found, whole)
}

// without returns what is in all and not in some.
func without(all, some []string) []string {
	skip := make(map[string]bool, len(some))
	for _, s := range some {
		skip[s] = true
	}
	var out []string
	for _, s := range all {
		if !skip[s] {
			out = append(out, s)
		}
	}
	return out
}

// pointers returns the objects named by the pointer files reachable from
// tips and not from known.
func pointers(ctx context.Context, repo *mirror.Repo, tips, known []string) ([]state.LFSObject, error) {
	seen := map[state.LFSObject]bool{}
	var out []state.LFSObject
	err := repo.SmallBlobs(ctx, tips, known, pointerLimit, func(content []byte) error {
		if o, ok := ParsePointer(content); ok && !seen[o] {
			seen[o] = true
			out = append(out, o)
		}
		return nil
	})
	return out, err
}

// adopt records an object whose file is already there: another repository
// brought it, or the state DB was lost.
func (m *Mirror) adopt(ctx context.Context, o state.LFSObject) (bool, error) {
	m.stored.RLock()
	defer m.stored.RUnlock()
	size, err := m.storage.Size(ctx, o.OID)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && size != o.Size) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, m.record(ctx, o)
}

// record notes a stored object in the state DB and in the budget.
func (m *Mirror) record(ctx context.Context, o state.LFSObject) error {
	// Under one lock, or report could count the object before this does.
	m.mu.Lock()
	defer m.mu.Unlock()
	added, err := m.state.RecordLFSStored(ctx, o, m.clock.Now())
	if err == nil && added {
		m.used += o.Size
		m.metrics.LFSObjects.Inc()
		m.metrics.LFSBytes.Set(float64(m.used))
	}
	return err
}
