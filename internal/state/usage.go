package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

const (
	// UsageSampleDays is how many days of samples are kept.
	UsageSampleDays = 400
	metaStorage     = "storage"
	secondsPerDay   = 24 * 60 * 60
)

// UsageBytes is disk space by what takes it.
type UsageBytes struct {
	// GitLive is what the live refs reach, GitRetained what only archived
	// history does, GitOther the rest of the repository directories.
	GitLive     int64
	GitRetained int64
	GitOther    int64
	// LFS is every stored LFS object once; LFSRetained the part of it only
	// archived history references.
	LFS         int64
	LFSRetained int64
	// Archive is the issues, pull requests and releases; ArchiveRetained the
	// part of it upstream has changed or deleted since.
	Archive         int64
	ArchiveRetained int64
}

// Git is the size of the repository directories.
func (b UsageBytes) Git() int64 { return b.GitLive + b.GitRetained + b.GitOther }

// Total is everything.
func (b UsageBytes) Total() int64 { return b.Git() + b.LFS + b.Archive }

// RepoUsage is the last measurement of a repository.
type RepoUsage struct {
	UsageBytes
	MeasuredAt time.Time
	// Key identifies what was measured (mirror.Repo.UsageKey and the LFS
	// objects).
	Key string
	// Snapshots is the length of the snapshot log.
	Snapshots int
	// Unattributed: too much history separates the snapshots to say what
	// each of them holds.
	Unattributed bool
	// LFSShared is the part of LFS another repository references too.
	LFSShared int64
}

// SnapshotUsage is what one snapshot of a repository holds.
type SnapshotUsage struct {
	TakenAt time.Time
	Expired bool
	// Git and LFS are everything it references, GitOwn and LFSOwn what is
	// freed when it alone expires.
	Git    int64
	GitOwn int64
	LFS    int64
	LFSOwn int64
	// ArchivedAt is when the first thing it needs was archived; zero while
	// nothing it needs expires.
	ArchivedAt time.Time
}

// StorageVolume is a volume as the writer last saw it.
type StorageVolume struct {
	// Git and LFS say what is on it.
	Git bool `json:"git"`
	LFS bool `json:"lfs"`
	// MinFree is the free space, in bytes, below which fetching pauses.
	Free    int64 `json:"free"`
	Total   int64 `json:"total"`
	MinFree int64 `json:"min_free"`
}

// Storage is what the writer records about the volumes and the limits, for
// the pages of every process.
type Storage struct {
	Volumes []StorageVolume `json:"volumes"`
	// Retention is the window; zero keeps everything.
	Retention time.Duration `json:"retention"`
	// LFS says that LFS objects are mirrored; LFSMaxTotal caps them, zero
	// is no cap.
	LFS         bool  `json:"lfs"`
	LFSMaxTotal int64 `json:"lfs_max_total"`
}

// SetStorage records the volumes and the limits.
func (s *Store) SetStorage(ctx context.Context, v Storage) error {
	text, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("state: storage: %w", err)
	}
	return s.SetMeta(ctx, metaStorage, string(text))
}

// Storage returns what SetStorage recorded last; ok is false when nothing
// has been.
func (s *Store) Storage(ctx context.Context) (v Storage, ok bool, err error) {
	text, ok, err := s.Meta(ctx, metaStorage)
	if err != nil || !ok {
		return v, false, err
	}
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		return v, false, fmt.Errorf("state: storage: %w", err)
	}
	return v, true, nil
}

// RecordUsage replaces the measurement of a repository. Its LFS and archive
// figures are left to SummariseUsage.
func (s *Store) RecordUsage(ctx context.Context, id int64, u RepoUsage, snapshots []SnapshotUsage) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO repo_usage (repo_id, measured_at, measured_key, disk_bytes, live_bytes, retained_bytes, snapshots, unattributed)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (repo_id) DO UPDATE SET measured_at = excluded.measured_at, measured_key = excluded.measured_key,
				disk_bytes = excluded.disk_bytes, live_bytes = excluded.live_bytes, retained_bytes = excluded.retained_bytes,
				snapshots = excluded.snapshots, unattributed = excluded.unattributed`,
			id, u.MeasuredAt.Unix(), u.Key, u.Git(), u.GitLive, u.GitRetained, u.Snapshots, u.Unattributed); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM repo_snapshots WHERE repo_id = ?`, id); err != nil {
			return err
		}
		insert, err := tx.PrepareContext(ctx, `
			INSERT INTO repo_snapshots (repo_id, taken_at, expired, git_bytes, git_own_bytes, lfs_bytes, lfs_own_bytes, archived_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer func() { _ = insert.Close() }()
		for _, n := range snapshots {
			if _, err := insert.ExecContext(ctx, id, n.TakenAt.Unix(), n.Expired, n.Git, n.GitOwn, n.LFS, n.LFSOwn, toUnix(n.ArchivedAt)); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetLFSRetained records which of the LFS objects a repository references
// only its archived history does.
func (s *Store) SetLFSRetained(ctx context.Context, id int64, oids []string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE lfs_refs SET retained = 0 WHERE repo_id = ? AND retained = 1`, id); err != nil {
			return err
		}
		for _, oid := range oids {
			if _, err := tx.ExecContext(ctx, `UPDATE lfs_refs SET retained = 1 WHERE repo_id = ? AND oid = ?`, id, oid); err != nil {
				return err
			}
		}
		return nil
	})
}

// ForgetUsage drops the measurement of a repository whose data is gone. The
// samples of the days it was there stay.
func (s *Store) ForgetUsage(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM repo_snapshots WHERE repo_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM repo_usage WHERE repo_id = ?`, id)
		return err
	})
}

// StoredLFS is a stored LFS object a repository references.
type StoredLFS struct {
	Size int64
	// Shared: another repository references it too.
	Shared bool
}

// StoredLFSOfRepo returns those objects by OID.
func (s *Store) StoredLFSOfRepo(ctx context.Context, id int64) (map[string]StoredLFS, error) {
	out := map[string]StoredLFS{}
	err := s.each(ctx, func(rows *sql.Rows) error {
		var oid string
		var o StoredLFS
		if err := rows.Scan(&oid, &o.Size, &o.Shared); err != nil {
			return err
		}
		out[oid] = o
		return nil
	}, `SELECT r.oid, r.size, EXISTS (SELECT 1 FROM lfs_refs x WHERE x.oid = r.oid AND x.size = r.size AND x.repo_id != r.repo_id)
		FROM lfs_refs r JOIN lfs_objects o ON o.oid = r.oid AND o.size = r.size WHERE r.repo_id = ?`, id)
	return out, err
}

// each runs a query and calls scan on every row.
func (s *Store) each(ctx context.Context, scan func(*sql.Rows) error, query string, args ...any) error {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("state: storage usage: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return fmt.Errorf("state: storage usage: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("state: storage usage: %w", err)
	}
	return nil
}

const (
	// ownerOf is the organisation of a repository r, as samples are keyed.
	ownerOf = `lower(substr(r.full_name, 1, instr(r.full_name, '/') - 1))`
	// storedRefs are the references to stored LFS objects: one row per
	// repository and object.
	storedRefs = `WITH refs AS (SELECT f.repo_id, f.oid, o.size, f.retained
		FROM lfs_refs f JOIN lfs_objects o ON o.oid = f.oid AND o.size = f.size) `
	insertSample = `INSERT INTO usage_samples
		(scope, key, day, repos, git_live_bytes, git_retained_bytes, git_other_bytes, archive_bytes, archive_retained_bytes, lfs_bytes, lfs_retained_bytes) `
	updateSample = ` ON CONFLICT (scope, key, day) DO UPDATE SET repos = excluded.repos,
		git_live_bytes = excluded.git_live_bytes, git_retained_bytes = excluded.git_retained_bytes,
		git_other_bytes = excluded.git_other_bytes, lfs_bytes = excluded.lfs_bytes, lfs_retained_bytes = excluded.lfs_retained_bytes,
		archive_bytes = excluded.archive_bytes, archive_retained_bytes = excluded.archive_retained_bytes`
	otherBytes = `max(u.disk_bytes - u.live_bytes - u.retained_bytes, 0)`
	// archiveSums are the bytes of each repository's archive.
	archiveSums = `SELECT repo_id, sum(bytes) AS bytes, sum(bytes * retained) AS retained FROM (
			SELECT v.repo_id, v.bytes, v.superseded_at IS NOT NULL OR i.deleted_at IS NOT NULL AS retained
				FROM archive_versions v JOIN archive_items i USING (repo_id, kind, number)
			UNION ALL SELECT repo_id, size, gone_at IS NOT NULL FROM archive_assets WHERE stored_at IS NOT NULL)
		GROUP BY repo_id`
)

// lfsSums are the LFS bytes of a repository or an organisation.
type lfsSums struct{ all, shared, retained int64 }

// SummariseUsage brings what is derived from the measurements up to date: the
// LFS and archive figures of each repository and today's samples. It returns the total.
// prune deletes the samples that are too old, and any of a later day; the
// caller must be sure of the clock, because they cannot be made again.
func (s *Store) SummariseUsage(ctx context.Context, now time.Time, prune bool) (UsageBytes, error) {
	var total UsageBytes
	// Read first: the queries can take a second when there are many LFS
	// objects, and no other write should have to wait for them.
	repos, orgs := map[int64]lfsSums{}, map[string]lfsSums{}
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var id int64
		var v lfsSums
		err := rows.Scan(&id, &v.all, &v.shared, &v.retained)
		repos[id] = v
		return err
	}, storedRefs+`, n AS (SELECT oid, count(*) AS holders FROM refs GROUP BY oid)
		SELECT repo_id, sum(size), sum(size * (holders > 1)), sum(size * retained)
		FROM refs JOIN n USING (oid) GROUP BY repo_id`); err != nil {
		return total, err
	}
	if err := s.each(ctx, func(rows *sql.Rows) error {
		var org string
		var v lfsSums
		err := rows.Scan(&org, &v.all, &v.retained)
		orgs[org] = v
		return err
	}, storedRefs+`SELECT org, sum(size), sum(size * retained) FROM (
			SELECT `+ownerOf+` AS org, refs.size, min(refs.retained) AS retained
			FROM refs JOIN repos r ON r.id = refs.repo_id GROUP BY org, refs.oid)
		GROUP BY org`); err != nil {
		return total, err
	}
	if err := s.each(ctx, func(rows *sql.Rows) error { return rows.Scan(&total.LFS, &total.LFSRetained) },
		storedRefs+`SELECT (SELECT coalesce(sum(size), 0) FROM lfs_objects),
			(SELECT coalesce(sum(size), 0) FROM (SELECT size, min(retained) AS retained FROM refs GROUP BY oid) WHERE retained = 1)`); err != nil {
		return total, err
	}

	day := now.Unix() / secondsPerDay
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE repo_usage SET lfs_bytes = 0, lfs_shared_bytes = 0, lfs_retained_bytes = 0 WHERE lfs_bytes != 0`); err != nil {
			return err
		}
		for id, v := range repos {
			if _, err := tx.ExecContext(ctx, `UPDATE repo_usage SET lfs_bytes = ?, lfs_shared_bytes = ?, lfs_retained_bytes = ? WHERE repo_id = ?`,
				v.all, v.shared, v.retained, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repo_usage SET archive_bytes = 0, archive_retained_bytes = 0 WHERE archive_bytes != 0`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE repo_usage SET archive_bytes = a.bytes, archive_retained_bytes = a.retained
			FROM (`+archiveSums+`) a WHERE a.repo_id = repo_usage.repo_id`); err != nil {
			return err
		}
		// WHERE true: without it SQLite takes ON CONFLICT for a join.
		if _, err := tx.ExecContext(ctx, insertSample+`
			SELECT 'repo', CAST(u.repo_id AS TEXT), ?, 1, u.live_bytes, u.retained_bytes, `+otherBytes+`,
				u.archive_bytes, u.archive_retained_bytes, u.lfs_bytes, u.lfs_retained_bytes
			FROM repo_usage u WHERE true`+updateSample, day); err != nil {
			return err
		}
		// Measured again below; an organisation that has gone has no more.
		if _, err := tx.ExecContext(ctx, `DELETE FROM usage_samples WHERE scope = 'org' AND day = ?`, day); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, insertSample+`
			SELECT 'org', `+ownerOf+`, ?, count(*), sum(u.live_bytes), sum(u.retained_bytes), sum(`+otherBytes+`),
				sum(u.archive_bytes), sum(u.archive_retained_bytes), 0, 0
			FROM repo_usage u JOIN repos r ON r.id = u.repo_id GROUP BY 2`, day); err != nil {
			return err
		}
		for org, v := range orgs {
			if _, err := tx.ExecContext(ctx, `UPDATE usage_samples SET lfs_bytes = ?, lfs_retained_bytes = ? WHERE scope = 'org' AND key = ? AND day = ?`,
				v.all, v.retained, org, day); err != nil {
				return err
			}
		}
		if err := tx.QueryRowContext(ctx, insertSample+`
			SELECT 'all', '', ?, count(*), coalesce(sum(u.live_bytes), 0), coalesce(sum(u.retained_bytes), 0), coalesce(sum(`+otherBytes+`), 0),
				coalesce(sum(u.archive_bytes), 0), coalesce(sum(u.archive_retained_bytes), 0), ?, ?
			FROM repo_usage u WHERE true`+updateSample+` RETURNING git_live_bytes, git_retained_bytes, git_other_bytes, archive_bytes, archive_retained_bytes`,
			day, total.LFS, total.LFSRetained).Scan(&total.GitLive, &total.GitRetained, &total.GitOther, &total.Archive, &total.ArchiveRetained); err != nil {
			return err
		}
		if !prune {
			return nil
		}
		// Later than today: the clock has been set back since.
		_, err := tx.ExecContext(ctx, `DELETE FROM usage_samples WHERE day <= ? OR day > ?`, day-UsageSampleDays, day)
		return err
	})
	return total, err
}

// repoKey is the key of a repository's samples.
func repoKey(id int64) string { return strconv.FormatInt(id, 10) }
