package mirror

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// maxSnapshotPage is the most snapshots one SnapshotsPage call returns.
const maxSnapshotPage = 200

// refInfoFormat prints NUL-separated fields, the subject last: it is the
// only one whose content upstream chooses freely.
const refInfoFormat = "--format=%(refname)%00%(objectname)%00%(objecttype)%00%(*objectname)%00%(*objecttype)%00%(creatordate:unix)%00%(contents:subject)"

// RefInfo describes one branch or tag.
type RefInfo struct {
	// Name is the short name ("main", "v1.0"); Ref the full ref name.
	Name string
	Ref  string
	// OID is the ref's target: for an annotated tag, the tag object.
	OID string
	// Commit is the commit the ref peels to; "" when it peels to
	// something else (a tag of a tree or a blob).
	Commit string
	// Time is the commit date, or the tagging date of an annotated tag.
	Time time.Time
	// Subject is the first line of the commit or tag message.
	Subject string
}

// Branches lists refs/heads, newest first, then by name.
func (r *Repo) Branches(ctx context.Context) ([]RefInfo, error) {
	return r.refInfos(ctx, headsPrefix)
}

// Tags lists refs/tags, newest first, then by name.
func (r *Repo) Tags(ctx context.Context) ([]RefInfo, error) {
	return r.refInfos(ctx, tagsPrefix)
}

func (r *Repo) refInfos(ctx context.Context, prefix string) ([]RefInfo, error) {
	out, err := r.browse(ctx, nil, "for-each-ref", refInfoFormat, prefix)
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: list refs: %w", r.id, err)
	}
	var infos []RefInfo
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.SplitN(line, "\x00", 7)
		if len(f) != 7 || !strings.HasPrefix(f[0], prefix) {
			continue
		}
		info := RefInfo{Name: strings.TrimPrefix(f[0], prefix), Ref: f[0], OID: f[1], Subject: f[6]}
		switch {
		case f[2] == "commit":
			info.Commit = f[1]
		case f[4] == "commit":
			info.Commit = f[3]
		}
		if unix, err := strconv.ParseInt(f[5], 10, 64); err == nil {
			info.Time = time.Unix(unix, 0).UTC()
		}
		infos = append(infos, info)
	}
	sort.SliceStable(infos, func(i, j int) bool {
		if !infos[i].Time.Equal(infos[j].Time) {
			return infos[i].Time.After(infos[j].Time)
		}
		return infos[i].Name < infos[j].Name
	})
	return infos, nil
}

// SnapshotsPage lists the snapshot log newest first: at most limit entries
// (clamped to 1..200) after skipping skip. Git stops walking the log at the
// end of the page.
func (r *Repo) SnapshotsPage(ctx context.Context, skip, limit int) ([]Snapshot, error) {
	limit = min(max(limit, 1), maxSnapshotPage)
	skip = min(max(skip, 0), maxLogSkip)
	snaps, _, err := r.snapshots(ctx, limit, "--skip="+strconv.Itoa(skip))
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	return snaps, nil
}
