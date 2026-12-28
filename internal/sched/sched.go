//go:build unix

// Package sched runs the mirror: every cycle it discovers what the GitHub
// App can read, reconciles that with the state DB (filters, renames,
// orphans, suspensions) and syncs every due repository on a bounded number
// of workers (docs/spec/03-sync.md).
package sched

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/justin13888/ghmirror/internal/archive"
	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/mirror"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/retention"
	"github.com/justin13888/ghmirror/internal/state"
)

const (
	// MetaLastCycle is the state meta key holding the Unix time the last
	// cycle completed, for processes that only read the state DB.
	MetaLastCycle = "sched_last_cycle"
	// PauseRateLimit is the pause reason while GitHub's global rate limit
	// holds the scheduler back; the others are the disk guard's.
	PauseRateLimit = "rate_limit"
	// OrphanAfter is the number of consecutive complete listings a
	// repository must be absent from before it is orphaned.
	OrphanAfter = 3
	// MaxBackoff caps the delay after repeated failures of one repository.
	MaxBackoff = time.Hour
	// maintenanceInterval is the minimum time between two maintenance runs
	// of one repository.
	maintenanceInterval = 24 * time.Hour
	// maxRepolls bounds the immediate re-syncs of a repository whose
	// upstream keeps moving; after that it waits for the next cycle.
	maxRepolls = 3
	// discoveryFreshness is how old the last complete discovery may be (or
	// two poll intervals, if that is longer) for retention to trust the
	// clock.
	discoveryFreshness = 15 * time.Minute
	pingTimeout        = 10 * time.Second
)

// Options configures a Scheduler. State, Mirrors, GitHub, Guard and
// Retention are required.
type Options struct {
	State   *state.Store
	Mirrors *mirror.Store
	GitHub  *github.Client
	// Guard is the disk guard; while it is tripped nothing is fetched.
	Guard *retention.Guard
	// Retention is the daily pass, which the scheduler starts.
	Retention *retention.Pass
	// LFS mirrors the LFS objects of a repository after its sync; nil when
	// that is off.
	LFS *lfs.Mirror
	// Archive reads the issues, pull requests and releases of a repository
	// after its sync; nil: it does not.
	Archive *archive.Archive
	// Storage is what the storage pages show next to what is measured.
	Storage StorageOptions
	// Filter decides which listed repositories are mirrored.
	Filter Filter
	// PollInterval is the time between cycles (config.PollInterval).
	PollInterval time.Duration
	// Workers is the number of repositories synced at once.
	Workers int
	// HealthcheckPingURL is requested after each completed cycle when set.
	HealthcheckPingURL string
	// HTTP sends the healthcheck ping; a client with a timeout when nil.
	HTTP  *http.Client
	Clock clock.Clock
	// Rand returns a number in [0, 1) for backoff jitter; math/rand when
	// nil.
	Rand func() float64
	// Wait blocks for d or until ctx ends, returning ctx's error then; a
	// timer when nil. Tests inject one that moves their clock instead.
	Wait    func(ctx context.Context, d time.Duration) error
	Logger  *slog.Logger
	Metrics *obs.Metrics
	Tracer  trace.Tracer
}

// Scheduler owns discovery and the sync loop. It is safe for concurrent use.
type Scheduler struct {
	state   *state.Store
	mirrors *mirror.Store
	gh      *github.Client
	guard   *retention.Guard
	pass    *retention.Pass
	lfs     *lfs.Mirror
	archive *archive.Archive
	storage StorageOptions
	filter  Filter
	poll    time.Duration
	pingURL string
	http    *http.Client
	clock   clock.Clock
	rand    func() float64
	wait    func(ctx context.Context, d time.Duration) error
	log     *slog.Logger
	metrics *obs.Metrics
	tracer  trace.Tracer
	runID   string

	// sem holds one slot per worker.
	sem chan struct{}
	// lfsSem holds one slot per repository whose LFS objects are being
	// fetched. They have their own: one large object must not keep other
	// repositories from being synced.
	lfsSem chan struct{}
	// archiveSem holds one slot per repository whose issues, pull requests or
	// releases are being read.
	archiveSem chan struct{}
	// usageSem holds the one measurement of a repository that may run.
	usageSem chan struct{}
	// summarising is held while the measurements are summed up.
	summarising sync.Mutex
	// jobs counts everything running in the background.
	jobs sync.WaitGroup

	mu sync.Mutex
	// seq numbers cycles.
	seq int
	// inflight holds the repositories queued or being synced, so that a
	// later cycle does not queue them again.
	inflight map[int64]bool
	// lfsInflight holds the repositories whose LFS objects are being, or
	// wait to be, fetched.
	lfsInflight map[int64]bool
	// archiving is the same for issues, pull requests and releases.
	archiving map[int64]bool
	// usage is what is known of each repository's measurement, measuring
	// holds the ones waiting for one or being measured.
	usage     map[int64]*repoUsage
	measuring map[int64]bool
	// usageChanged is true when a measurement is not in the sums yet,
	// usageDay the day of the last sample. pruneOwed is true when old
	// samples were left then, because the clock was not to be trusted.
	usageChanged bool
	usageDay     string
	pruneOwed    bool
	// maintained is when each repository was last maintained.
	maintained map[int64]time.Time
	// retaining is true while a retention pass runs in the background.
	retaining bool
	// wasTripped is the disk guard's answer the last time a pass could
	// have been started for it.
	wasTripped bool
	status     Status
}

// New validates the options and returns a Scheduler; nothing runs yet.
func New(opts Options) (*Scheduler, error) {
	if opts.State == nil || opts.Mirrors == nil || opts.GitHub == nil || opts.Guard == nil || opts.Retention == nil {
		return nil, errors.New("sched: Options.State, Mirrors, GitHub, Guard and Retention are required")
	}
	if opts.PollInterval <= 0 || opts.Workers <= 0 {
		return nil, errors.New("sched: Options.PollInterval and Options.Workers must be positive")
	}
	s := &Scheduler{
		state: opts.State, mirrors: opts.Mirrors, gh: opts.GitHub, guard: opts.Guard, pass: opts.Retention,
		filter: opts.Filter, poll: opts.PollInterval, pingURL: opts.HealthcheckPingURL,
		http: opts.HTTP, clock: opts.Clock, rand: opts.Rand, wait: opts.Wait,
		log: opts.Logger, metrics: opts.Metrics, tracer: opts.Tracer,
		lfs:         opts.LFS,
		archive:     opts.Archive,
		archiveSem:  make(chan struct{}, opts.Workers),
		archiving:   map[int64]bool{},
		storage:     opts.Storage,
		sem:         make(chan struct{}, opts.Workers),
		lfsSem:      make(chan struct{}, opts.Workers),
		inflight:    map[int64]bool{},
		lfsInflight: map[int64]bool{},
		usageSem:    make(chan struct{}, 1),
		usage:       map[int64]*repoUsage{},
		measuring:   map[int64]bool{},
		maintained:  map[int64]time.Time{},
	}
	if s.http == nil {
		s.http = &http.Client{Timeout: pingTimeout}
	}
	if s.clock == nil {
		s.clock = clock.System{}
	}
	if s.rand == nil {
		s.rand = rand.Float64
	}
	if s.wait == nil {
		s.wait = waitTimer
	}
	if s.log == nil {
		s.log = obs.Discard()
	}
	if s.metrics == nil {
		s.metrics = obs.NewMetrics()
	}
	if s.tracer == nil {
		s.tracer = noop.NewTracerProvider().Tracer(obs.TracerName)
	}
	s.runID = strconv.FormatInt(s.clock.Now().Unix(), 36)
	s.metrics.Paused.WithLabelValues(PauseRateLimit).Set(0)
	return s, nil
}

func waitTimer(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Run starts a cycle every poll interval until ctx is cancelled. A cycle
// whose repositories are still syncing does not hold the next one back. On
// cancellation the git children are stopped, Run waits for the workers and
// returns nil. The only error is being started on a read-only repository
// store: this process is not the writer and must not schedule anything.
//
// Run does not recover the repositories: the caller runs
// mirror.Store.RecoverAll once at startup, before Run (serve does).
func (s *Scheduler) Run(ctx context.Context) error {
	if s.mirrors.ReadOnly() {
		return fmt.Errorf("sched: %w", mirror.ErrReadOnly)
	}
	for ctx.Err() == nil {
		cctx, c := s.begin(ctx)
		s.jobs.Go(func() { s.conclude(cctx, c) })
		// The interval is measured from the start of the cycle; a slow
		// discovery shortens the wait but never removes it.
		rest := max(s.poll-s.clock.Now().Sub(c.start), time.Second)
		if s.wait(ctx, rest) != nil {
			break
		}
	}
	s.jobs.Wait()
	return nil //nolint:nilerr // cancellation is how Run is asked to stop, not a failure
}

// Cycle runs one cycle and waits for everything it started: discovery, the
// syncs it dispatched, their LFS objects, issues, pull requests and releases, a
// retention pass if one was due, and measuring what changed.
func (s *Scheduler) Cycle(ctx context.Context) CycleResult {
	cctx, c := s.begin(ctx)
	return s.conclude(cctx, c)
}

// conclude finishes a cycle, waits for what follows it and sums up the
// storage used.
func (s *Scheduler) conclude(ctx context.Context, c *cycle) CycleResult {
	res := s.finish(ctx, c)
	c.after.Wait()
	s.summarise(ctx, c)
	return res
}

// Status is what the status page shows about the scheduler.
type Status struct {
	// CycleID identifies the cycle that finished last.
	CycleID string
	// LastCycleAt is when a cycle last completed: discovery was complete
	// and nothing was paused. Zero before the first one.
	LastCycleAt       time.Time
	LastCycleDuration time.Duration
	// LastDiscoveryAt is when discovery last saw a complete listing.
	LastDiscoveryAt time.Time
	// DiscoveryError is why the most recent discovery was not complete;
	// empty when it was.
	DiscoveryError string
	// PausedReason is "" while syncing, else retention.PauseReason,
	// retention.PauseUnknown or PauseRateLimit.
	PausedReason string
	// PausedUntil is when a rate-limit pause ends.
	PausedUntil time.Time
	// DiskFree and DiskTotal are the disk guard's last measurement.
	DiskFree  uint64
	DiskTotal uint64
	// InFlight is the number of repositories queued or syncing.
	InFlight int
	// Counts is the number of repositories in each status.
	Counts map[state.Status]int
}

// Status returns the scheduler's current view.
func (s *Scheduler) Status(ctx context.Context) (Status, error) {
	counts, err := s.state.CountByStatus(ctx)
	if err != nil {
		return Status{}, err
	}
	s.mu.Lock()
	st := s.status
	st.InFlight = len(s.inflight)
	s.mu.Unlock()
	st.Counts = counts
	st.PausedReason, st.PausedUntil = s.paused(s.guard.Reason())
	st.DiskFree, st.DiskTotal = s.guard.Usage()
	return st, nil
}

// paused returns why nothing is fetched right now, and until when if that
// is known: the disk guard's reason when it has one, else the global
// rate-limit pause.
func (s *Scheduler) paused(guard string) (string, time.Time) {
	until := s.gh.PausedUntil()
	limited := 0.0
	if !until.IsZero() {
		limited = 1
	}
	s.metrics.Paused.WithLabelValues(PauseRateLimit).Set(limited)
	switch {
	case guard != "":
		return guard, time.Time{}
	case limited == 1:
		return PauseRateLimit, until
	}
	return "", time.Time{}
}
