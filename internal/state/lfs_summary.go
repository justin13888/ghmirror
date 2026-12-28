package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// LFSSummary sums up LFS objects for the pages and the metrics.
type LFSSummary struct {
	// Objects and Bytes are what is stored.
	Objects int
	Bytes   int64
	// Missing counts the references to objects that are not stored, by why.
	Missing map[LFSProblem]int
	// LastError is one of the errors behind it; "" when there is none.
	LastError string
}

// MissingTotal is the number of references to objects that are not stored.
func (s LFSSummary) MissingTotal() int {
	n := 0
	for _, c := range s.Missing {
		n += c
	}
	return n
}

// Any reports whether there is anything to tell.
func (s LFSSummary) Any() bool { return s.Objects > 0 || s.MissingTotal() > 0 || s.LastError != "" }

// LFSTotals sums up the whole mirror. A stored object counts once, however
// many repositories reference it.
func (s *Store) LFSTotals(ctx context.Context) (LFSSummary, error) {
	return s.lfsSummary(ctx, `SELECT count(*), coalesce(sum(size), 0) FROM lfs_objects WHERE ? = 0`, 0)
}

// LFSOfRepo sums up what one repository references.
func (s *Store) LFSOfRepo(ctx context.Context, id int64) (LFSSummary, error) {
	return s.lfsSummary(ctx, `
		SELECT count(*), coalesce(sum(o.size), 0)
		FROM lfs_refs r JOIN lfs_objects o ON o.oid = r.oid AND o.size = r.size WHERE r.repo_id = ?`, id)
}

// lfsSummary completes what the query says is stored with what is missing,
// of one repository or, with ID 0, of all.
func (s *Store) lfsSummary(ctx context.Context, stored string, id int64) (LFSSummary, error) {
	out := LFSSummary{Missing: map[LFSProblem]int{}}
	fail := func(err error) (LFSSummary, error) {
		return LFSSummary{}, fmt.Errorf("state: summarise LFS objects: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, stored, id).Scan(&out.Objects, &out.Bytes); err != nil {
		return fail(err)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.problem, count(*), max(r.last_error)
		FROM lfs_refs r LEFT JOIN lfs_objects o ON o.oid = r.oid AND o.size = r.size
		WHERE o.oid IS NULL AND (?1 = 0 OR r.repo_id = ?1) GROUP BY r.problem`, id)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var problem LFSProblem
		var n int
		var text string
		if err := rows.Scan(&problem, &n, &text); err != nil {
			return fail(err)
		}
		out.Missing[problem] = n
		if text != "" {
			out.LastError = text
		}
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	// A repository that could not be searched or asked about at all says
	// more than one object that failed.
	var text string
	err = s.db.QueryRowContext(ctx, `
		SELECT last_error FROM lfs_repos WHERE last_error != '' AND (?1 = 0 OR repo_id = ?1) ORDER BY repo_id LIMIT 1`, id).Scan(&text)
	switch {
	case err == nil:
		out.LastError = text
	case !errors.Is(err, sql.ErrNoRows):
		return fail(err)
	}
	return out, nil
}
