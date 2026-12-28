package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// LFSProblem is why a referenced LFS object is not stored.
type LFSProblem string

// The problems of docs/spec/06-state.md.
const (
	// LFSPending: not asked for yet.
	LFSPending LFSProblem = "pending"
	// LFSTooLarge: over the cap on one object.
	LFSTooLarge LFSProblem = "too_large"
	// LFSBudget: it would exceed the cap on all objects together.
	LFSBudget LFSProblem = "budget"
	// LFSDisk: it would take the volume below its free-space threshold.
	LFSDisk LFSProblem = "disk"
	// LFSError: upstream did not deliver it.
	LFSError LFSProblem = "error"
)

// LFSProblems lists every problem.
func LFSProblems() []LFSProblem {
	return []LFSProblem{LFSPending, LFSTooLarge, LFSBudget, LFSDisk, LFSError}
}

// LFSObject names an LFS object the way a pointer file does.
type LFSObject struct {
	// OID is the SHA-256 of the content in lower-case hex.
	OID  string
	Size int64
}

// LFSRef is a repository's reference to an object that is not stored.
type LFSRef struct {
	LFSObject
	Problem       LFSProblem
	LastError     string
	FailCount     int
	NextAttemptAt time.Time
}

// LFSRepo is how far a repository's history has been searched for pointers,
// and how the last attempt to mirror its objects went.
type LFSRepo struct {
	// Tips are the object IDs everything reachable from which has been
	// searched; nil when nothing has.
	Tips []string
	// OldestArchive is the timestamp of the oldest archive ref at that
	// time; zero when there was none.
	OldestArchive int64
	LastError     string
	FailCount     int
	NextAttemptAt time.Time
}

// LFSRepo returns the LFS state of a repository; the zero value when there
// is none.
func (s *Store) LFSRepo(ctx context.Context, id int64) (LFSRepo, error) {
	var r LFSRepo
	var tips sql.NullString
	var next sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT tips, oldest_archive, last_error, fail_count, next_attempt_at FROM lfs_repos WHERE repo_id = ?`, id).
		Scan(&tips, &r.OldestArchive, &r.LastError, &r.FailCount, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return LFSRepo{}, nil
	}
	if err != nil {
		return LFSRepo{}, fmt.Errorf("state: LFS state of repository %d: %w", id, err)
	}
	if tips.Valid {
		r.Tips = strings.Fields(tips.String)
		if r.Tips == nil {
			r.Tips = []string{} // searched, and there was nothing
		}
	}
	r.NextAttemptAt = fromUnix(next)
	return r, nil
}

// LFSRepoIDs lists the repositories with LFS state.
func (s *Store) LFSRepoIDs(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repo_id FROM lfs_repos ORDER BY repo_id`)
	if err != nil {
		return nil, fmt.Errorf("state: list LFS repositories: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("state: list LFS repositories: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list LFS repositories: %w", err)
	}
	return ids, nil
}

// RecordLFSScan notes that a repository's history has been searched up to
// scan.Tips and adds the references found. With replace the search covered
// the whole history, and references it did not find are dropped.
func (s *Store) RecordLFSScan(ctx context.Context, id int64, scan LFSRepo, found []LFSObject, replace bool) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if replace {
			if err := dropLFSRefs(ctx, tx, id, found); err != nil {
				return err
			}
		}
		insert, err := tx.PrepareContext(ctx, `INSERT INTO lfs_refs (repo_id, oid, size) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`)
		if err != nil {
			return err
		}
		defer func() { _ = insert.Close() }()
		for _, o := range found {
			if _, err := insert.ExecContext(ctx, id, o.OID, o.Size); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO lfs_repos (repo_id, tips, oldest_archive) VALUES (?, ?, ?)
			ON CONFLICT (repo_id) DO UPDATE SET tips = excluded.tips, oldest_archive = excluded.oldest_archive`,
			id, strings.Join(scan.Tips, "\n"), scan.OldestArchive)
		return err
	})
}

// dropLFSRefs deletes the references of a repository that are not in keep.
func dropLFSRefs(ctx context.Context, tx *sql.Tx, id int64, keep []LFSObject) error {
	kept := make(map[LFSObject]bool, len(keep))
	for _, o := range keep {
		kept[o] = true
	}
	rows, err := tx.QueryContext(ctx, `SELECT oid, size FROM lfs_refs WHERE repo_id = ?`, id)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var gone []LFSObject
	for rows.Next() {
		var o LFSObject
		if err := rows.Scan(&o.OID, &o.Size); err != nil {
			return err
		}
		if !kept[o] {
			gone = append(gone, o)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, o := range gone {
		if _, err := tx.ExecContext(ctx, `DELETE FROM lfs_refs WHERE repo_id = ? AND oid = ? AND size = ?`, id, o.OID, o.Size); err != nil {
			return err
		}
	}
	return nil
}

// RecordLFSAttempt notes how mirroring a repository's objects went as a
// whole. An empty text is success and clears the backoff. The text must
// already be free of secrets.
func (s *Store) RecordLFSAttempt(ctx context.Context, id int64, errText string, nextAttempt time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO lfs_repos (repo_id, last_error, fail_count, next_attempt_at) VALUES (?1, ?2, ?2 != '', ?3)
			ON CONFLICT (repo_id) DO UPDATE SET last_error = excluded.last_error, next_attempt_at = excluded.next_attempt_at,
				fail_count = CASE WHEN excluded.last_error = '' THEN 0 ELSE fail_count + 1 END`,
			id, clip(errText), toUnix(nextAttempt))
		return err
	})
}

// clip bounds an error text to be stored.
func clip(text string) string {
	if len(text) > maxErrorLen {
		return strings.ToValidUTF8(text[:maxErrorLen], "") + "..."
	}
	return text
}

// ForgetLFSRepo drops everything known about a repository's LFS objects.
func (s *Store) ForgetLFSRepo(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM lfs_refs WHERE repo_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM lfs_repos WHERE repo_id = ?`, id)
		return err
	})
}

// MissingLFS returns the objects a repository references that are not
// stored, the smallest first.
func (s *Store) MissingLFS(ctx context.Context, id int64) ([]LFSRef, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.oid, r.size, r.problem, r.last_error, r.fail_count, r.next_attempt_at
		FROM lfs_refs r LEFT JOIN lfs_objects o ON o.oid = r.oid AND o.size = r.size
		WHERE r.repo_id = ? AND o.oid IS NULL ORDER BY r.size, r.oid`, id)
	if err != nil {
		return nil, fmt.Errorf("state: missing LFS objects of repository %d: %w", id, err)
	}
	defer func() { _ = rows.Close() }()
	var out []LFSRef
	for rows.Next() {
		var r LFSRef
		var next sql.NullInt64
		if err := rows.Scan(&r.OID, &r.Size, &r.Problem, &r.LastError, &r.FailCount, &next); err != nil {
			return nil, fmt.Errorf("state: missing LFS objects of repository %d: %w", id, err)
		}
		r.NextAttemptAt = fromUnix(next)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: missing LFS objects of repository %d: %w", id, err)
	}
	return out, nil
}

// SetLFSProblem records why objects of a repository wait. Failures already
// counted are kept.
func (s *Store) SetLFSProblem(ctx context.Context, id int64, problem LFSProblem, objects []LFSObject) error {
	if len(objects) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, o := range objects {
			if _, err := tx.ExecContext(ctx, `
				UPDATE lfs_refs SET problem = ?, last_error = '' WHERE repo_id = ? AND oid = ? AND size = ?`,
				string(problem), id, o.OID, o.Size); err != nil {
				return err
			}
		}
		return nil
	})
}

// RecordLFSFailure notes that upstream did not deliver an object, and when
// to ask again.
func (s *Store) RecordLFSFailure(ctx context.Context, id int64, o LFSObject, errText string, nextAttempt time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE lfs_refs SET problem = 'error', last_error = ?, fail_count = fail_count + 1, next_attempt_at = ?
			WHERE repo_id = ? AND oid = ? AND size = ?`, clip(errText), toUnix(nextAttempt), id, o.OID, o.Size)
		return err
	})
}

// RecordLFSStored notes that an object is stored, and reports whether that
// is new.
func (s *Store) RecordLFSStored(ctx context.Context, o LFSObject, now time.Time) (bool, error) {
	added := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO lfs_objects (oid, size, stored_at) VALUES (?, ?, ?)
			ON CONFLICT (oid) DO UPDATE SET size = excluded.size WHERE size != excluded.size`, o.OID, o.Size, now.Unix())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return nil
		}
		added = true
		// Should the object ever be lost, it is wanted again at once.
		_, err = tx.ExecContext(ctx, `
			UPDATE lfs_refs SET problem = 'pending', last_error = '', fail_count = 0, next_attempt_at = NULL WHERE oid = ? AND size = ?`,
			o.OID, o.Size)
		return err
	})
	return added, err
}

// ForgetLFSObject notes that an object is not stored any more.
func (s *Store) ForgetLFSObject(ctx context.Context, oid string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM lfs_objects WHERE oid = ?`, oid)
		return err
	})
}

// LFSObjects returns the objects recorded as stored: size by OID.
func (s *Store) LFSObjects(ctx context.Context) (map[string]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT oid, size FROM lfs_objects`)
	if err != nil {
		return nil, fmt.Errorf("state: list LFS objects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var o LFSObject
		if err := rows.Scan(&o.OID, &o.Size); err != nil {
			return nil, fmt.Errorf("state: list LFS objects: %w", err)
		}
		out[o.OID] = o.Size
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("state: list LFS objects: %w", err)
	}
	return out, nil
}

// LFSReferenced reports whether any repository references an object.
func (s *Store) LFSReferenced(ctx context.Context, oid string) (bool, error) {
	var yes bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM lfs_refs WHERE oid = ?)`, oid).Scan(&yes); err != nil {
		return false, fmt.Errorf("state: LFS references: %w", err)
	}
	return yes, nil
}

// LFSReference looks up an object for a reader of one repository: whether
// that repository references it, and whether it is stored. The size is the
// stored object's, or what the pointer claims while there is none.
func (s *Store) LFSReference(ctx context.Context, id int64, oid string) (size int64, referenced, stored bool, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT r.size, o.oid IS NOT NULL
		FROM lfs_refs r LEFT JOIN lfs_objects o ON o.oid = r.oid AND o.size = r.size
		WHERE r.repo_id = ? AND r.oid = ? ORDER BY o.oid IS NULL LIMIT 1`, id, oid).Scan(&size, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, fmt.Errorf("state: LFS object of repository %d: %w", id, err)
	}
	return size, true, stored, nil
}
