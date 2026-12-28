package state

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// UsageSample is the figures of one day.
type UsageSample struct {
	UsageBytes
	// Day is its start, in UTC.
	Day time.Time
	// Repos is the number of repositories measured.
	Repos int
}

const sampleColumns = `day, repos, git_live_bytes, git_retained_bytes, git_other_bytes, lfs_bytes, lfs_retained_bytes, archive_bytes, archive_retained_bytes`

func scanSample(rows *sql.Rows, dest ...any) (UsageSample, error) {
	var v UsageSample
	var day int64
	err := rows.Scan(append(dest, &day, &v.Repos, &v.GitLive, &v.GitRetained, &v.GitOther, &v.LFS, &v.LFSRetained, &v.Archive, &v.ArchiveRetained)...)
	v.Day = time.Unix(day*secondsPerDay, 0).UTC()
	return v, err
}

func (s *Store) samples(ctx context.Context, scope, key string) ([]UsageSample, error) {
	var out []UsageSample
	err := s.each(ctx, func(rows *sql.Rows) error {
		v, err := scanSample(rows)
		out = append(out, v)
		return err
	}, `SELECT `+sampleColumns+` FROM usage_samples WHERE scope = ? AND key = ? ORDER BY day`, scope, key)
	return out, err
}

// UsageHistory returns the samples of the whole mirror, oldest first.
func (s *Store) UsageHistory(ctx context.Context) ([]UsageSample, error) {
	return s.samples(ctx, "all", "")
}

// OrgUsageHistory returns the samples of an organisation, oldest first.
func (s *Store) OrgUsageHistory(ctx context.Context, org string) ([]UsageSample, error) {
	return s.samples(ctx, "org", strings.ToLower(org))
}

// RepoUsageHistory returns the samples of a repository, oldest first.
func (s *Store) RepoUsageHistory(ctx context.Context, id int64) ([]UsageSample, error) {
	return s.samples(ctx, "repo", repoKey(id))
}

// OrgUsage is an organisation in the newest sample.
type OrgUsage struct {
	UsageBytes
	// Org is its name in lower case.
	Org   string
	Repos int
}

// UsageByOrg returns the organisations of the newest sample, the largest
// first.
func (s *Store) UsageByOrg(ctx context.Context) ([]OrgUsage, error) {
	var out []OrgUsage
	err := s.each(ctx, func(rows *sql.Rows) error {
		var org string
		v, err := scanSample(rows, &org)
		out = append(out, OrgUsage{UsageBytes: v.UsageBytes, Org: org, Repos: v.Repos})
		return err
	}, `SELECT key, `+sampleColumns+` FROM usage_samples
		WHERE scope = 'org' AND day = (SELECT max(day) FROM usage_samples WHERE scope = 'all')
		ORDER BY git_live_bytes + git_retained_bytes + git_other_bytes + lfs_bytes + archive_bytes DESC, key`)
	return out, err
}

// MeasuredRepo is a repository with its last measurement.
type MeasuredRepo struct {
	Repo
	Usage RepoUsage
}

const usageColumns = `u.measured_at, u.measured_key, u.live_bytes, u.retained_bytes, ` + otherBytes + `,
	u.snapshots, u.unattributed, u.lfs_bytes, u.lfs_shared_bytes, u.lfs_retained_bytes, u.archive_bytes, u.archive_retained_bytes`

func (u *RepoUsage) dest(at *int64) []any {
	return []any{
		at, &u.Key, &u.GitLive, &u.GitRetained, &u.GitOther, &u.Snapshots, &u.Unattributed, &u.LFS, &u.LFSShared, &u.LFSRetained,
		&u.Archive, &u.ArchiveRetained,
	}
}

// MeasuredRepos returns the measured repositories, the largest first, limit
// of them after skipping offset: of one organisation, or of all when org is
// empty.
func (s *Store) MeasuredRepos(ctx context.Context, org string, offset, limit int) ([]MeasuredRepo, error) {
	var out []MeasuredRepo
	err := s.each(ctx, func(rows *sql.Rows) error {
		var m MeasuredRepo
		var at int64
		if err := rows.Scan(append([]any{&m.ID, &m.FullName, &m.Status}, m.Usage.dest(&at)...)...); err != nil {
			return err
		}
		m.Usage.MeasuredAt = time.Unix(at, 0).UTC()
		out = append(out, m)
		return nil
	}, `SELECT r.id, r.full_name, r.status, `+usageColumns+` FROM repo_usage u JOIN repos r ON r.id = u.repo_id
		WHERE ?1 = '' OR `+ownerOf+` = ?1
		ORDER BY u.live_bytes + u.retained_bytes + `+otherBytes+` + u.lfs_bytes + u.archive_bytes DESC, r.id LIMIT ?2 OFFSET ?3`,
		strings.ToLower(org), limit, offset)
	return out, err
}

// CountMeasured returns how many repositories have been measured, and how
// many have been mirrored and not measured yet: of one organisation, or of
// all when org is empty.
func (s *Store) CountMeasured(ctx context.Context, org string) (measured, waiting int, err error) {
	err = s.each(ctx, func(rows *sql.Rows) error { return rows.Scan(&measured, &waiting) }, `
		SELECT count(u.repo_id), count(*) FILTER (WHERE u.repo_id IS NULL AND r.last_success_at IS NOT NULL AND r.status != 'expired')
		FROM repos r LEFT JOIN repo_usage u ON u.repo_id = r.id WHERE ?1 = '' OR `+ownerOf+` = ?1`, strings.ToLower(org))
	return measured, waiting, err
}

// OrgName returns an organisation's name as GitHub spells it, or ErrNotFound
// when no repository of it is known.
func (s *Store) OrgName(ctx context.Context, org string) (string, error) {
	name := ""
	err := s.each(ctx, func(rows *sql.Rows) error {
		var full string
		err := rows.Scan(&full)
		name, _, _ = strings.Cut(full, "/")
		return err
	}, `SELECT r.full_name FROM repos r WHERE `+ownerOf+` = ? ORDER BY r.id DESC LIMIT 1`, strings.ToLower(org))
	if err == nil && name == "" {
		err = ErrNotFound
	}
	return name, err
}

// RepoUsage returns the last measurement of a repository; ok is false when it
// has not been measured.
func (s *Store) RepoUsage(ctx context.Context, id int64) (u RepoUsage, ok bool, err error) {
	err = s.each(ctx, func(rows *sql.Rows) error {
		var at int64
		if err := rows.Scan(u.dest(&at)...); err != nil {
			return err
		}
		u.MeasuredAt, ok = time.Unix(at, 0).UTC(), true
		return nil
	}, `SELECT `+usageColumns+` FROM repo_usage u WHERE u.repo_id = ?`, id)
	return u, ok, err
}

// SnapshotUsages returns the measured snapshots of a repository, the newest
// first, limit of them after skipping offset.
func (s *Store) SnapshotUsages(ctx context.Context, id int64, offset, limit int) ([]SnapshotUsage, error) {
	var out []SnapshotUsage
	err := s.each(ctx, func(rows *sql.Rows) error {
		var v SnapshotUsage
		var taken int64
		var archived sql.NullInt64
		if err := rows.Scan(&taken, &v.Expired, &v.Git, &v.GitOwn, &v.LFS, &v.LFSOwn, &archived); err != nil {
			return err
		}
		v.TakenAt, v.ArchivedAt = time.Unix(taken, 0).UTC(), fromUnix(archived)
		out = append(out, v)
		return nil
	}, `SELECT taken_at, expired, git_bytes, git_own_bytes, lfs_bytes, lfs_own_bytes, archived_at
		FROM repo_snapshots WHERE repo_id = ? ORDER BY taken_at DESC LIMIT ? OFFSET ?`, id, limit, offset)
	return out, err
}
