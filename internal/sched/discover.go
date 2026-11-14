//go:build unix

package sched

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"

	"github.com/justin13888/ghmirror/internal/state"
)

// unlistedOwner is the owner part of the placeholder name given to a
// repository directory found on disk that no listing has named yet. GitHub
// logins cannot start with a hyphen, so it cannot collide with a real one.
const unlistedOwner = "-unlisted-"

// listing is what one discovery learned.
type listing struct {
	// repos are the repositories of every installation whose listing was
	// complete.
	repos map[int64]state.Discovered
	// suspended holds the installations that are suspended; their
	// repositories cannot be listed and are neither present nor missing.
	suspended map[int64]bool
	// incomplete is true when some installation's listing failed: what is
	// absent from repos may simply be in the listing that is missing.
	incomplete bool
}

// discover lists every installation and its repositories and reconciles
// the state DB with what arrived. What a complete listing shows (new
// repositories, renames, transfers, reappearances) is applied installation
// by installation, so one failing installation does not keep the others'
// new repositories from being mirrored. What a listing does not show counts
// only when every listing was complete: a repository absent from one may
// have moved to the installation whose listing failed. The error names
// every listing that failed; a failed installations listing changes nothing.
func (s *Scheduler) discover(ctx context.Context, log *slog.Logger) error {
	insts, err := s.gh.Installations(ctx)
	if err != nil {
		return err
	}
	l := listing{repos: map[int64]state.Discovered{}, suspended: map[int64]bool{}}
	var errs []error
	for _, inst := range insts {
		if inst.Suspended() {
			l.suspended[inst.ID] = true
			continue
		}
		repos, err := s.gh.Repositories(ctx, inst.ID)
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			l.incomplete = true
			errs = append(errs, err)
			log.WarnContext(ctx, "discovery: cannot list an installation's repositories",
				"installation_id", inst.ID, "account", inst.Account, "error", err.Error())
			continue
		}
		for _, r := range repos {
			l.repos[r.ID] = state.Discovered{
				ID: r.ID, InstallationID: inst.ID, FullName: r.FullName,
				Private: r.Private, Archived: r.Archived, Fork: r.Fork,
			}
		}
	}
	errs = append(errs, s.reconcile(ctx, log, l))
	return errors.Join(errs...)
}

// reconcile applies a listing. A repository it cannot update is logged and
// reported, and does not stop the others.
func (s *Scheduler) reconcile(ctx context.Context, log *slog.Logger, l listing) error {
	all, err := s.state.ListRepos(ctx, state.ListFilter{})
	if err != nil {
		return err
	}
	rows := make(map[int64]state.Repo, len(all))
	for _, r := range all {
		rows[r.ID] = r
	}
	var errs []error
	fail := func(id int64, err error) {
		log.ErrorContext(ctx, "discovery: cannot update repository", "repo_id", id, "error", err.Error())
		errs = append(errs, fmt.Errorf("repository %d: %w", id, err))
	}

	ids := make([]int64, 0, len(l.repos))
	for id := range l.repos {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		if err := s.present(ctx, log, l.repos[id], rows); err != nil {
			fail(id, err)
		}
	}
	if l.incomplete {
		return errors.Join(errs...)
	}
	// Everything below draws a conclusion from absence.
	for _, row := range all {
		if _, listed := l.repos[row.ID]; listed {
			continue
		}
		if err := s.absent(ctx, log, row, l); err != nil {
			fail(row.ID, err)
		}
	}
	if err := s.adopt(ctx, log, l, rows); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// present handles a repository the listing names: insert or refresh the
// row (a rename or transfer updates the name and installation; the old
// name stays resolvable), then move it to the status the filter and its
// reappearance call for.
func (s *Scheduler) present(ctx context.Context, log *slog.Logger, d state.Discovered, rows map[int64]state.Repo) error {
	now := s.clock.Now()
	log = log.With("repo_id", d.ID)
	allowed := s.filter.Match(d.FullName, d.Archived, d.Fork)
	row, known := rows[d.ID]
	if !known || row.MissingCount != 0 || row.InstallationID != d.InstallationID || row.FullName != d.FullName ||
		row.Private != d.Private || row.Archived != d.Archived || row.Fork != d.Fork {
		initial := state.StatusPending
		if !allowed {
			initial = state.StatusSkipped
		}
		updated, created, err := s.state.UpsertRepo(ctx, d, initial, now)
		if err != nil {
			return err
		}
		switch {
		case created:
			log.InfoContext(ctx, "discovered repository", "name", d.FullName, "status", string(initial))
		case row.FullName != d.FullName || row.InstallationID != d.InstallationID:
			log.InfoContext(ctx, "repository renamed or transferred", "name", d.FullName, "old_name", row.FullName,
				"installation_id", d.InstallationID)
		}
		row = updated
	}
	var next state.Status
	switch {
	case row.Status == state.StatusExpired && !allowed:
		// Filtered and already removed: there is nothing left to keep.
		return nil
	case !allowed && row.Status != state.StatusSkipped:
		// Filtered after having been mirrored: the data stays and the
		// retention clock starts, as for an orphan.
		next = state.StatusSkipped
	case allowed && !row.Status.Syncable():
		// Back from skipped, orphaned, suspended or expired.
		next = state.StatusPending
	default:
		return nil
	}
	if err := s.state.SetStatus(ctx, d.ID, next, now); err != nil {
		return err
	}
	log.InfoContext(ctx, "repository status changed", "name", d.FullName, "from", string(row.Status), "to", string(next))
	return nil
}

// absent handles a repository of the state DB that no listing names, when
// every listing was complete.
func (s *Scheduler) absent(ctx context.Context, log *slog.Logger, row state.Repo, l listing) error {
	now := s.clock.Now()
	log = log.With("repo_id", row.ID)
	switch {
	case row.Status == state.StatusExpired || row.Status == state.StatusOrphaned || row.Status == state.StatusSkipped:
		return nil // already on the retention clock, or gone
	case l.suspended[row.InstallationID]:
		// Its installation is suspended: GitHub does not list it, which
		// says nothing about whether it still exists.
		if row.Status == state.StatusSuspended {
			return nil
		}
		log.WarnContext(ctx, "installation suspended: repository is not synced", "name", row.FullName)
		return s.state.SetStatus(ctx, row.ID, state.StatusSuspended, now)
	case row.InstallationID <= 0 && len(l.suspended) > 0:
		// A directory adopted after the state DB was lost, whose
		// installation is unknown: it may belong to a suspended one, so it
		// is held, not counted, until every installation can be listed.
		return nil
	}
	missing, err := s.state.IncrementMissing(ctx, row.ID)
	if err != nil {
		return err
	}
	if missing < OrphanAfter {
		log.InfoContext(ctx, "repository missing from a complete listing", "name", row.FullName, "missing_count", missing)
		return nil
	}
	log.WarnContext(ctx, "repository orphaned: kept and served, removed after the retention window",
		"name", row.FullName, "missing_count", missing)
	return s.state.SetStatus(ctx, row.ID, state.StatusOrphaned, now)
}

// adopt gives a state row to every repository directory that has none and
// that the listing does not name: after the state DB was lost, what GitHub
// still lists is re-adopted by present, and what it no longer lists must
// become an orphan through the usual count instead of staying on disk
// unaccounted for. Nothing is ever deleted here.
func (s *Scheduler) adopt(ctx context.Context, log *slog.Logger, l listing, rows map[int64]state.Repo) error {
	onDisk, err := s.mirrors.IDs()
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range onDisk {
		if _, listed := l.repos[id]; listed {
			continue
		}
		if _, known := rows[id]; known {
			continue
		}
		d := state.Discovered{ID: id, FullName: unlistedOwner + "/" + strconv.FormatInt(id, 10)}
		if _, _, err := s.state.UpsertRepo(ctx, d, state.StatusPending, s.clock.Now()); err != nil {
			errs = append(errs, fmt.Errorf("repository %d: %w", id, err))
			continue
		}
		// This listing is the first one it is missing from, unless a
		// suspended installation may be hiding it (see absent).
		if len(l.suspended) == 0 {
			if _, err := s.state.IncrementMissing(ctx, id); err != nil {
				errs = append(errs, fmt.Errorf("repository %d: %w", id, err))
				continue
			}
		}
		log.WarnContext(ctx, "adopted a repository directory that no listing names", "repo_id", id)
	}
	return errors.Join(errs...)
}
