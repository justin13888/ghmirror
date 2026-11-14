package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// maxErrorLen bounds the stored error text; git can be verbose.
const maxErrorLen = 2000

// exec runs one UPDATE on a repository row and maps "no row" to ErrNotFound.
func (s *Store) exec(ctx context.Context, id int64, query string, args ...any) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 { // SQLite counts matched rows, changed or not
			return fmt.Errorf("%w: repository %d", ErrNotFound, id)
		}
		return nil
	})
}

// SetStatus moves a repository to a status. Entering orphaned or skipped
// starts the retention clock (orphaned_at), unless it is already running;
// returning to pending, ok, failing or suspended stops it. Becoming
// syncable again also clears the backoff so the next cycle picks it up.
func (s *Store) SetStatus(ctx context.Context, id int64, status Status, now time.Time) error {
	if !status.Valid() {
		return fmt.Errorf("state: invalid status %q", status)
	}
	switch status {
	case StatusOrphaned, StatusSkipped:
		return s.exec(ctx, id,
			`UPDATE repos SET status = ?, orphaned_at = coalesce(orphaned_at, ?) WHERE id = ?`,
			string(status), now.Unix(), id)
	case StatusExpired:
		return s.exec(ctx, id,
			`UPDATE repos SET status = ?, orphaned_at = coalesce(orphaned_at, ?), size_bytes = 0, next_attempt_at = NULL WHERE id = ?`,
			string(status), now.Unix(), id)
	case StatusPending, StatusOK, StatusFailing:
		return s.exec(ctx, id, `
			UPDATE repos SET
				orphaned_at = NULL, missing_count = 0,
				next_attempt_at = CASE WHEN status IN ('pending', 'ok', 'failing') THEN next_attempt_at ELSE NULL END,
				fail_count      = CASE WHEN status IN ('pending', 'ok', 'failing') THEN fail_count ELSE 0 END,
				status = ?
			WHERE id = ?`, string(status), id)
	default: // suspended
		return s.exec(ctx, id, `UPDATE repos SET status = ?, orphaned_at = NULL WHERE id = ?`, string(status), id)
	}
}

// RecordSuccess notes a successful sync: status ok, failures and backoff
// cleared, size updated. A repository that is no longer syncable (it was
// orphaned or suspended while the sync ran) keeps its status.
func (s *Store) RecordSuccess(ctx context.Context, id int64, now time.Time, sizeBytes int64) error {
	return s.exec(ctx, id, `
		UPDATE repos SET
			status = CASE WHEN status IN ('pending', 'ok', 'failing') THEN 'ok' ELSE status END,
			last_sync_at = ?, last_success_at = ?, last_error = '', fail_count = 0,
			next_attempt_at = NULL, size_bytes = ?
		WHERE id = ?`, now.Unix(), now.Unix(), sizeBytes, id)
}

// RecordFailure notes a failed sync and when to try again. It returns the
// number of consecutive failures so far, which the caller's next backoff is
// computed from. The error text must already be free of secrets; it is
// truncated, not inspected.
func (s *Store) RecordFailure(ctx context.Context, id int64, now time.Time, errText string, nextAttempt time.Time) (int, error) {
	if len(errText) > maxErrorLen {
		errText = strings.ToValidUTF8(errText[:maxErrorLen], "") + "..."
	}
	var failCount int
	err := s.tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			UPDATE repos SET
				status = CASE WHEN status IN ('pending', 'ok', 'failing') THEN 'failing' ELSE status END,
				last_sync_at = ?, last_error = ?, fail_count = fail_count + 1, next_attempt_at = ?
			WHERE id = ?
			RETURNING fail_count`, now.Unix(), errText, toUnix(nextAttempt), id).Scan(&failCount)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: repository %d", ErrNotFound, id)
		}
		return err
	})
	return failCount, err
}

// SetNextAttempt schedules the next sync; the zero time means "as soon as
// possible" (used to re-poll at once when upstream moved mid-sync).
func (s *Store) SetNextAttempt(ctx context.Context, id int64, at time.Time) error {
	return s.exec(ctx, id, `UPDATE repos SET next_attempt_at = ? WHERE id = ?`, toUnix(at), id)
}

// SetSize records the repository's size on disk.
func (s *Store) SetSize(ctx context.Context, id int64, sizeBytes int64) error {
	return s.exec(ctx, id, `UPDATE repos SET size_bytes = ? WHERE id = ?`, sizeBytes, id)
}

// IncrementMissing counts one more complete listing the repository was
// absent from and returns the new count. The caller orphans it at 3.
func (s *Store) IncrementMissing(ctx context.Context, id int64) (int, error) {
	var count int
	err := s.tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx,
			`UPDATE repos SET missing_count = missing_count + 1 WHERE id = ? RETURNING missing_count`, id).Scan(&count)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: repository %d", ErrNotFound, id)
		}
		return err
	})
	return count, err
}

// ResetMissing clears the missing count without touching anything else.
func (s *Store) ResetMissing(ctx context.Context, id int64) error {
	return s.exec(ctx, id, `UPDATE repos SET missing_count = 0 WHERE id = ?`, id)
}

// DueRepos returns the syncable repositories whose next attempt is not in
// the future, those never attempted first, then the longest-waiting.
func (s *Store) DueRepos(ctx context.Context, now time.Time) ([]Repo, error) {
	return s.queryRepos(ctx, `SELECT `+repoColumns+` FROM repos r
		WHERE r.status IN ('pending', 'ok', 'failing')
		  AND (r.next_attempt_at IS NULL OR r.next_attempt_at <= ?)
		ORDER BY coalesce(r.last_sync_at, 0), r.id`, now.Unix())
}

// ExpiredOrphans returns the repositories whose retention clock started
// before the cutoff and whose data is still on disk: orphaned ones, and
// skipped ones (which may or may not have been cloned; the caller checks).
func (s *Store) ExpiredOrphans(ctx context.Context, cutoff time.Time) ([]Repo, error) {
	return s.queryRepos(ctx, `SELECT `+repoColumns+` FROM repos r
		WHERE r.status IN ('orphaned', 'skipped') AND r.orphaned_at IS NOT NULL AND r.orphaned_at < ?
		ORDER BY r.id`, cutoff.Unix())
}

// Resolve finds the repository a web or git request names. The reference
// is "owner/name", or "owner/name~<id>" to address one specific repository
// that has (or had) that name.
//
// For a plain name the current holder wins over repositories that merely
// used to have it, an active repository wins over an orphaned or skipped
// one, and the most recently seen wins after that. Expired repositories
// resolve only through the ~<id> form.
func (s *Store) Resolve(ctx context.Context, ref string) (Repo, error) {
	name, id, err := splitRef(ref)
	if err != nil {
		return Repo{}, fmt.Errorf("%w: %q", ErrNotFound, ref)
	}
	query := `SELECT ` + repoColumns + ` FROM repo_names n JOIN repos r ON r.id = n.repo_id WHERE n.name = ?`
	args := []any{name}
	if id != 0 {
		query += ` AND r.id = ?`
		args = append(args, id)
	} else {
		query += ` AND r.status != 'expired'
			ORDER BY n.current DESC,
				CASE WHEN r.status IN ('pending', 'ok', 'failing') THEN 0 WHEN r.status = 'suspended' THEN 1 ELSE 2 END,
				n.seen_at DESC, r.id DESC
			LIMIT 1`
	}
	repo, err := scanRepo(s.db.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Repo{}, fmt.Errorf("%w: %q", ErrNotFound, ref)
	}
	if err != nil {
		return Repo{}, fmt.Errorf("state: resolve %q: %w", ref, err)
	}
	return repo, nil
}

// splitRef parses "owner/name" or "owner/name~<id>" into the lower-cased
// name and the ID (0 when absent).
func splitRef(ref string) (string, int64, error) {
	name, idText, hasID := strings.Cut(ref, "~")
	name = normalizeName(name)
	if !validFullName(name) {
		return "", 0, errors.New("invalid repository name")
	}
	if !hasID {
		return name, 0, nil
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != idText {
		return "", 0, errors.New("invalid repository ID")
	}
	return name, id, nil
}

// Names returns every name of a repository, the current one first.
func (s *Store) Names(ctx context.Context, id int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM repo_names WHERE repo_id = ? ORDER BY current DESC, seen_at DESC, name`, id)
	if err != nil {
		return nil, fmt.Errorf("state: names of repository %d: %w", id, err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("state: names of repository %d: %w", id, err)
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: names of repository %d: %w", id, err)
	}
	return names, nil
}
