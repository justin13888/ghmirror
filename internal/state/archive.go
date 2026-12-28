package state

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ArchiveKind is a kind of what is archived next to a repository.
type ArchiveKind string

// The kinds.
const (
	ArchiveIssue   ArchiveKind = "issue"
	ArchivePull    ArchiveKind = "pull"
	ArchiveRelease ArchiveKind = "release"
)

// ArchiveSync is how far a kind has been read from upstream. Zero times mean
// "never".
type ArchiveSync struct {
	Kind        ArchiveKind
	AttemptedAt time.Time
	// SyncedAt is the start of the last sync that succeeded, FullAt of the
	// last one that read whole listings.
	SyncedAt  time.Time
	FullAt    time.Time
	LastError string
}

// ArchiveItem is an issue, a pull request or a release.
type ArchiveItem struct {
	Kind ArchiveKind
	// Number is the number of an issue or a pull request, the ID of a
	// release.
	Number int64
	Title  string
	State  string
	Author string
	// CreatedAt, UpdatedAt and ActivityAt are upstream's; the last is the
	// newest time of anything in it.
	CreatedAt      time.Time
	UpdatedAt      time.Time
	ActivityAt     time.Time
	FetchedAt      time.Time
	Comments       int
	ReviewComments int
	// Version is the current version, from 1.
	Version int
	// DeletedAt is when it was found to be gone upstream.
	DeletedAt time.Time
}

// ArchiveVersion is one version of an item.
type ArchiveVersion struct {
	Version int
	TakenAt time.Time
	// SupersededAt is zero for the current version.
	SupersededAt time.Time
	Bytes        int64
}

// ArchiveAsset is a file of a release.
type ArchiveAsset struct {
	ID        int64
	ReleaseID int64
	Name      string
	Size      int64
	// StoredAt is zero until it is; LastError says why.
	StoredAt  time.Time
	GoneAt    time.Time
	LastError string
}

// ArchiveRef names a version, or an asset when Kind is empty.
type ArchiveRef struct {
	RepoID  int64
	Kind    ArchiveKind
	Number  int64
	Version int
	Bytes   int64
}

// ArchiveSyncs returns what is known of each kind that was ever read.
func (s *Store) ArchiveSyncs(ctx context.Context, repoID int64) ([]ArchiveSync, error) {
	var out []ArchiveSync
	err := s.each(ctx, func(rows *sql.Rows) error {
		var v ArchiveSync
		var attempted, synced, full sql.NullInt64
		err := rows.Scan(&v.Kind, &attempted, &synced, &full, &v.LastError)
		v.AttemptedAt, v.SyncedAt, v.FullAt = fromUnix(attempted), fromUnix(synced), fromUnix(full)
		out = append(out, v)
		return err
	}, `SELECT kind, attempted_at, synced_at, full_at, last_error FROM archive_syncs WHERE repo_id = ? ORDER BY kind`, repoID)
	return out, err
}

// RecordArchiveSync replaces what is known of a kind.
func (s *Store) RecordArchiveSync(ctx context.Context, repoID int64, v ArchiveSync) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO archive_syncs (repo_id, kind, attempted_at, synced_at, full_at, last_error) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (repo_id, kind) DO UPDATE SET attempted_at = excluded.attempted_at, synced_at = excluded.synced_at,
				full_at = excluded.full_at, last_error = excluded.last_error`,
			repoID, v.Kind, toUnix(v.AttemptedAt), toUnix(v.SyncedAt), toUnix(v.FullAt), v.LastError)
		return err
	})
}

const itemColumns = `kind, number, title, state, author, created_at, updated_at, activity_at, fetched_at,
	comments, review_comments, version, deleted_at`

func scanItem(row scanner) (ArchiveItem, error) {
	var v ArchiveItem
	var created, updated, activity, fetched, deleted sql.NullInt64
	err := row.Scan(&v.Kind, &v.Number, &v.Title, &v.State, &v.Author, &created, &updated, &activity, &fetched,
		&v.Comments, &v.ReviewComments, &v.Version, &deleted)
	v.CreatedAt, v.UpdatedAt, v.ActivityAt = fromUnix(created), fromUnix(updated), fromUnix(activity)
	v.FetchedAt, v.DeletedAt = fromUnix(fetched), fromUnix(deleted)
	return v, err
}

// ArchiveItem returns an item, or ErrNotFound.
func (s *Store) ArchiveItem(ctx context.Context, repoID int64, kind ArchiveKind, number int64) (ArchiveItem, error) {
	v, err := scanItem(s.db.QueryRowContext(ctx, `SELECT `+itemColumns+` FROM archive_items
		WHERE repo_id = ? AND kind = ? AND number = ?`, repoID, kind, number))
	if errors.Is(err, sql.ErrNoRows) {
		return v, fmt.Errorf("%w: %s %d", ErrNotFound, kind, number)
	}
	if err != nil {
		return v, fmt.Errorf("state: archive item: %w", err)
	}
	return v, nil
}

// ArchiveItems returns the items of a kind, the highest number first, limit
// of them after skipping offset; limit -1 is no limit. state keeps only
// those in it, unless it is empty.
func (s *Store) ArchiveItems(ctx context.Context, repoID int64, kind ArchiveKind, state string, offset, limit int) ([]ArchiveItem, error) {
	order := "number"
	if kind == ArchiveRelease {
		order = "created_at DESC, number"
	}
	var out []ArchiveItem
	err := s.each(ctx, func(rows *sql.Rows) error {
		v, err := scanItem(rows)
		out = append(out, v)
		return err
	}, `SELECT `+itemColumns+` FROM archive_items WHERE repo_id = ?1 AND kind = ?2 AND (?3 = '' OR state = ?3)
		ORDER BY `+order+` DESC LIMIT ?4 OFFSET ?5`, repoID, kind, state, limit, offset)
	return out, err
}

// PutArchiveItem records an item as it is now. A version other than the
// recorded one is new: it has so many bytes, and supersedes the last one.
func (s *Store) PutArchiveItem(ctx context.Context, repoID int64, v ArchiveItem, bytes int64) error {
	return s.PutArchiveVersions(ctx, repoID, []ArchiveItem{v}, []int64{bytes})
}

// PutArchiveVersions is PutArchiveItem for several versions, the oldest
// first, with the bytes of each: all of them are recorded, or none.
func (s *Store) PutArchiveVersions(ctx context.Context, repoID int64, versions []ArchiveItem, bytes []int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for i, v := range versions {
			if err := putArchiveItem(ctx, tx, repoID, v, bytes[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func putArchiveItem(ctx context.Context, tx *sql.Tx, repoID int64, v ArchiveItem, bytes int64) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO archive_items (repo_id, `+itemColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (repo_id, kind, number) DO UPDATE SET title = excluded.title, state = excluded.state,
			author = excluded.author, created_at = excluded.created_at, updated_at = excluded.updated_at,
			activity_at = excluded.activity_at, fetched_at = excluded.fetched_at, comments = excluded.comments,
			review_comments = excluded.review_comments, version = excluded.version, deleted_at = excluded.deleted_at`,
		repoID, v.Kind, v.Number, v.Title, v.State, v.Author, v.CreatedAt.Unix(), v.UpdatedAt.Unix(), v.ActivityAt.Unix(),
		v.FetchedAt.Unix(), v.Comments, v.ReviewComments, v.Version, toUnix(v.DeletedAt)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO archive_versions (repo_id, kind, number, version, taken_at, bytes) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING`, repoID, v.Kind, v.Number, v.Version, v.FetchedAt.Unix(), bytes); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE archive_versions SET superseded_at = ? WHERE repo_id = ? AND kind = ? AND number = ? AND version != ? AND superseded_at IS NULL`,
		v.FetchedAt.Unix(), repoID, v.Kind, v.Number, v.Version)
	return err
}

// SetArchiveDeleted notes that an item is gone upstream; one that was noted
// before keeps its time.
func (s *Store) SetArchiveDeleted(ctx context.Context, repoID int64, kind ArchiveKind, number int64, at time.Time) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE archive_items SET deleted_at = ?
			WHERE repo_id = ? AND kind = ? AND number = ? AND deleted_at IS NULL`, at.Unix(), repoID, kind, number)
		return err
	})
}

// ArchiveVersions returns the versions kept of an item, the newest first.
func (s *Store) ArchiveVersions(ctx context.Context, repoID int64, kind ArchiveKind, number int64) ([]ArchiveVersion, error) {
	var out []ArchiveVersion
	err := s.each(ctx, func(rows *sql.Rows) error {
		var v ArchiveVersion
		var taken, superseded sql.NullInt64
		err := rows.Scan(&v.Version, &taken, &superseded, &v.Bytes)
		v.TakenAt, v.SupersededAt = fromUnix(taken), fromUnix(superseded)
		out = append(out, v)
		return err
	}, `SELECT version, taken_at, superseded_at, bytes FROM archive_versions
		WHERE repo_id = ? AND kind = ? AND number = ? ORDER BY version DESC`, repoID, kind, number)
	return out, err
}

// PutArchiveAsset records an asset as it is now.
func (s *Store) PutArchiveAsset(ctx context.Context, repoID int64, v ArchiveAsset) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO archive_assets (repo_id, id, release_id, name, size, stored_at, gone_at, last_error) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (repo_id, id) DO UPDATE SET release_id = excluded.release_id, name = excluded.name, size = excluded.size,
				stored_at = excluded.stored_at, gone_at = excluded.gone_at, last_error = excluded.last_error`,
			repoID, v.ID, v.ReleaseID, v.Name, v.Size, toUnix(v.StoredAt), toUnix(v.GoneAt), v.LastError)
		return err
	})
}

// ArchiveAssets returns every asset known of a repository, by ID.
func (s *Store) ArchiveAssets(ctx context.Context, repoID int64) (map[int64]ArchiveAsset, error) {
	out := map[int64]ArchiveAsset{}
	err := s.each(ctx, func(rows *sql.Rows) error {
		var v ArchiveAsset
		var stored, gone sql.NullInt64
		err := rows.Scan(&v.ID, &v.ReleaseID, &v.Name, &v.Size, &stored, &gone, &v.LastError)
		v.StoredAt, v.GoneAt = fromUnix(stored), fromUnix(gone)
		out[v.ID] = v
		return err
	}, `SELECT id, release_id, name, size, stored_at, gone_at, last_error FROM archive_assets WHERE repo_id = ?`, repoID)
	return out, err
}

// ExpiredArchive returns what was superseded or found gone before the
// cutoff: versions, and assets.
func (s *Store) ExpiredArchive(ctx context.Context, cutoff time.Time) ([]ArchiveRef, error) {
	var out []ArchiveRef
	err := s.each(ctx, func(rows *sql.Rows) error {
		var v ArchiveRef
		err := rows.Scan(&v.RepoID, &v.Kind, &v.Number, &v.Version, &v.Bytes)
		out = append(out, v)
		return err
	}, `SELECT v.repo_id, v.kind, v.number, v.version, v.bytes
			FROM archive_versions v JOIN archive_items i USING (repo_id, kind, number)
			WHERE v.superseded_at < ?1 OR i.deleted_at < ?1
		UNION ALL SELECT repo_id, '', id, 0, CASE WHEN stored_at IS NULL THEN 0 ELSE size END FROM archive_assets WHERE gone_at < ?1`, cutoff.Unix())
	return out, err
}

// ForgetArchived drops the row of a version or an asset whose file is gone,
// and with the last version the item.
func (s *Store) ForgetArchived(ctx context.Context, v ArchiveRef) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if v.Kind == "" {
			_, err := tx.ExecContext(ctx, `DELETE FROM archive_assets WHERE repo_id = ? AND id = ?`, v.RepoID, v.Number)
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM archive_versions WHERE repo_id = ? AND kind = ? AND number = ? AND version = ?`,
			v.RepoID, v.Kind, v.Number, v.Version); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM archive_items WHERE repo_id = ?1 AND kind = ?2 AND number = ?3
			AND NOT EXISTS (SELECT 1 FROM archive_versions WHERE repo_id = ?1 AND kind = ?2 AND number = ?3)`, v.RepoID, v.Kind, v.Number)
		return err
	})
}

// ForgetArchive drops everything known of a repository's archive.
func (s *Store) ForgetArchive(ctx context.Context, repoID int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, query := range []string{
			`DELETE FROM archive_items WHERE repo_id = ?`, // and their versions
			`DELETE FROM archive_assets WHERE repo_id = ?`, `DELETE FROM archive_syncs WHERE repo_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, query, repoID); err != nil {
				return err
			}
		}
		return nil
	})
}
