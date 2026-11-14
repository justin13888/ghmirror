package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Status is the lifecycle state of a repository.
type Status string

// The statuses of docs/spec.md section 6.
const (
	// StatusPending: discovered, not synced successfully yet.
	StatusPending Status = "pending"
	// StatusOK: the last sync succeeded.
	StatusOK Status = "ok"
	// StatusFailing: the last sync failed; backing off.
	StatusFailing Status = "failing"
	// StatusOrphaned: gone from upstream listings; data kept and served.
	StatusOrphaned Status = "orphaned"
	// StatusSuspended: its installation is suspended.
	StatusSuspended Status = "suspended"
	// StatusSkipped: excluded by a filter.
	StatusSkipped Status = "skipped"
	// StatusExpired: orphaned past retention; the data is gone.
	StatusExpired Status = "expired"
)

// Valid reports whether s is a known status.
func (s Status) Valid() bool {
	switch s {
	case StatusPending, StatusOK, StatusFailing, StatusOrphaned, StatusSuspended, StatusSkipped, StatusExpired:
		return true
	}
	return false
}

// Syncable reports whether the scheduler syncs repositories in this status.
func (s Status) Syncable() bool {
	return s == StatusPending || s == StatusOK || s == StatusFailing
}

// Repo is one row of the repos table. Zero times mean "never".
type Repo struct {
	ID             int64
	InstallationID int64
	// FullName is owner/repo as GitHub spells it.
	FullName string
	Status   Status
	Private  bool
	Archived bool
	Fork     bool
	// MissingCount is the number of consecutive complete listings the
	// repository was absent from.
	MissingCount int
	// OrphanedAt is since when retention treats the repository as an
	// orphan (orphaned, or skipped).
	OrphanedAt    time.Time
	LastSyncAt    time.Time
	LastSuccessAt time.Time
	LastError     string
	// FailCount is the number of consecutive failed syncs.
	FailCount     int
	NextAttemptAt time.Time
	SizeBytes     int64
}

// Discovered is what a listing says about a repository.
type Discovered struct {
	ID             int64
	InstallationID int64
	FullName       string
	Private        bool
	Archived       bool
	Fork           bool
}

const repoColumns = `r.id, r.installation_id, r.full_name, r.status, r.private, r.archived, r.fork,
	r.missing_count, r.orphaned_at, r.last_sync_at, r.last_success_at, r.last_error,
	r.fail_count, r.next_attempt_at, r.size_bytes`

type scanner interface {
	Scan(dest ...any) error
}

func scanRepo(row scanner) (Repo, error) {
	var r Repo
	var orphaned, lastSync, lastSuccess, next sql.NullInt64
	err := row.Scan(&r.ID, &r.InstallationID, &r.FullName, &r.Status, &r.Private, &r.Archived, &r.Fork,
		&r.MissingCount, &orphaned, &lastSync, &lastSuccess, &r.LastError,
		&r.FailCount, &next, &r.SizeBytes)
	if err != nil {
		return Repo{}, err
	}
	r.OrphanedAt, r.LastSyncAt = fromUnix(orphaned), fromUnix(lastSync)
	r.LastSuccessAt, r.NextAttemptAt = fromUnix(lastSuccess), fromUnix(next)
	return r, nil
}

func fromUnix(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.Unix(v.Int64, 0).UTC()
}

func toUnix(t time.Time) sql.NullInt64 {
	if t.IsZero() {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: t.Unix(), Valid: true}
}

// normalizeName lower-cases a repository name for lookups.
func normalizeName(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// UpsertRepo records what a complete listing said about a repository. A new
// repository is inserted with the initial status (pending, or skipped when
// a filter excludes it). An existing one keeps its status and sync history;
// its installation, name and flags are refreshed and its missing count is
// reset. A changed name becomes the current name; the old one stays as a
// historical name. It returns the row and whether it was created.
func (s *Store) UpsertRepo(ctx context.Context, d Discovered, initial Status, now time.Time) (Repo, bool, error) {
	if d.ID <= 0 || !validFullName(d.FullName) {
		return Repo{}, false, fmt.Errorf("state: invalid repository %d %q", d.ID, d.FullName)
	}
	if !initial.Valid() {
		return Repo{}, false, fmt.Errorf("state: invalid status %q", initial)
	}
	var repo Repo
	created := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO repos (id, installation_id, full_name, status, private, archived, fork, orphaned_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO NOTHING`,
			d.ID, d.InstallationID, d.FullName, string(initial), d.Private, d.Archived, d.Fork,
			orphanedAtFor(initial, now))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 1 {
			created = true
		} else if _, err := tx.ExecContext(ctx, `
			UPDATE repos SET installation_id = ?, full_name = ?, private = ?, archived = ?, fork = ?, missing_count = 0
			WHERE id = ?`, d.InstallationID, d.FullName, d.Private, d.Archived, d.Fork, d.ID); err != nil {
			return err
		}
		name := normalizeName(d.FullName)
		if _, err := tx.ExecContext(ctx,
			`UPDATE repo_names SET current = 0 WHERE repo_id = ? AND name != ?`, d.ID, name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO repo_names (name, repo_id, current, seen_at) VALUES (?, ?, 1, ?)
			ON CONFLICT (name, repo_id) DO UPDATE SET current = 1, seen_at = excluded.seen_at`,
			name, d.ID, now.Unix()); err != nil {
			return err
		}
		repo, err = scanRepo(tx.QueryRowContext(ctx, `SELECT `+repoColumns+` FROM repos r WHERE r.id = ?`, d.ID))
		return err
	})
	return repo, created, err
}

// validFullName accepts owner/repo: one slash, no "~" (which the web
// routes use to attach an ID), nothing that could be a path trick.
func validFullName(name string) bool {
	owner, repo, ok := strings.Cut(name, "/")
	if !ok || owner == "" || repo == "" || strings.ContainsAny(name, "~ \t\n\x00") {
		return false
	}
	return !strings.Contains(repo, "/")
}

func orphanedAtFor(status Status, now time.Time) sql.NullInt64 {
	if status == StatusOrphaned || status == StatusSkipped || status == StatusExpired {
		return toUnix(now)
	}
	return sql.NullInt64{}
}

// GetRepo returns the repository with the given ID, or ErrNotFound.
func (s *Store) GetRepo(ctx context.Context, id int64) (Repo, error) {
	repo, err := scanRepo(s.db.QueryRowContext(ctx, `SELECT `+repoColumns+` FROM repos r WHERE r.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Repo{}, fmt.Errorf("%w: repository %d", ErrNotFound, id)
	}
	if err != nil {
		return Repo{}, fmt.Errorf("state: get repository %d: %w", id, err)
	}
	return repo, nil
}

// ListFilter narrows ListRepos. The zero value lists everything.
type ListFilter struct {
	// Statuses keeps only these statuses when non-empty.
	Statuses []Status
	// Query keeps repositories whose name contains it, case-insensitively.
	Query string
	// InstallationID keeps one installation's repositories when non-zero.
	InstallationID int64
}

// ListRepos returns repositories ordered by lower-cased name, then ID.
func (s *Store) ListRepos(ctx context.Context, f ListFilter) ([]Repo, error) {
	query := `SELECT ` + repoColumns + ` FROM repos r WHERE 1 = 1`
	var args []any
	if len(f.Statuses) > 0 {
		marks := make([]string, len(f.Statuses))
		for i, st := range f.Statuses {
			marks[i] = "?"
			args = append(args, string(st))
		}
		query += ` AND r.status IN (` + strings.Join(marks, ", ") + `)`
	}
	if q := normalizeName(f.Query); q != "" {
		query += ` AND instr(lower(r.full_name), ?) > 0`
		args = append(args, q)
	}
	if f.InstallationID != 0 {
		query += ` AND r.installation_id = ?`
		args = append(args, f.InstallationID)
	}
	query += ` ORDER BY lower(r.full_name), r.id`
	return s.queryRepos(ctx, query, args...)
}

func (s *Store) queryRepos(ctx context.Context, query string, args ...any) ([]Repo, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("state: list repositories: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var repos []Repo
	for rows.Next() {
		r, err := scanRepo(rows)
		if err != nil {
			return nil, fmt.Errorf("state: list repositories: %w", err)
		}
		repos = append(repos, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list repositories: %w", err)
	}
	return repos, nil
}

// CountByStatus returns how many repositories are in each status.
func (s *Store) CountByStatus(ctx context.Context) (map[Status]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status, count(*) FROM repos GROUP BY status`)
	if err != nil {
		return nil, fmt.Errorf("state: count repositories: %w", err)
	}
	defer func() { _ = rows.Close() }()
	counts := map[Status]int{}
	for rows.Next() {
		var st Status
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, fmt.Errorf("state: count repositories: %w", err)
		}
		counts[st] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: count repositories: %w", err)
	}
	return counts, nil
}
