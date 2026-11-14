package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// Errors of the snapshot queries.
var (
	// ErrBeforeFirstSnapshot: the time asked for precedes the first
	// observation (or nothing was ever observed).
	ErrBeforeFirstSnapshot = errors.New("mirror: no snapshot at or before that time")
	// ErrSnapshotExpired: retention removed a tip the snapshot refers to.
	ErrSnapshotExpired = errors.New("mirror: snapshot refers to objects removed by retention")
	// ErrEmptySnapshot: the snapshot has no refs, so there is nothing to
	// bundle.
	ErrEmptySnapshot = errors.New("mirror: snapshot has no refs")
)

// maxBatchOutput caps the output of the batched object reads.
const maxBatchOutput = 1 << 30

// Snapshot is one entry of the snapshot log.
type Snapshot struct {
	// Commit is the snapshot log commit.
	Commit string
	// Time is when the change was observed.
	Time time.Time
	// Changes are the ref changes the snapshot recorded.
	Changes []Change
	// Expired is true when a tip of the snapshot's ref map no longer
	// exists: it cannot be browsed or bundled in full any more.
	Expired bool
}

// listSnapshots reads up to limit log entries, newest first (0: all).
func (r *Repo) listSnapshots(ctx context.Context, tip string, limit int) ([]Snapshot, error) {
	if tip == "" {
		return nil, nil
	}
	args := []string{"log", "-z", "--format=%H %ct%n%B"}
	if limit > 0 {
		args = append(args, "-n", strconv.Itoa(limit))
	}
	args = append(args, "--end-of-options", tip)
	res, err := r.store.git.Run(ctx, gitx.Cmd{Dir: r.dir, Args: args, MaxStdout: maxBatchOutput})
	if err != nil {
		return nil, fmt.Errorf("read snapshot log: %w", err)
	}
	var snaps []Snapshot
	for entry := range bytes.SplitSeq(res.Stdout, []byte{0}) {
		if len(bytes.TrimSpace(entry)) == 0 {
			continue
		}
		header, body, _ := strings.Cut(string(entry), "\n")
		commit, ct, ok := strings.Cut(header, " ")
		if !ok {
			return nil, fmt.Errorf("read snapshot log: unexpected entry %q", header)
		}
		unix, err := strconv.ParseInt(ct, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("read snapshot log: commit date: %w", err)
		}
		s := Snapshot{Commit: commit, Time: time.Unix(unix, 0).UTC()}
		for line := range strings.SplitSeq(body, "\n") {
			if c, ok := parseChange(line); ok {
				s.Changes = append(s.Changes, c)
			}
		}
		snaps = append(snaps, s)
	}
	return snaps, nil
}

// Snapshots lists the snapshot log, newest first, at most limit entries
// (0: all). Every entry is listed even when retention has removed its
// objects; those are marked Expired.
func (r *Repo) Snapshots(ctx context.Context, limit int) ([]Snapshot, error) {
	st, err := r.readState(ctx)
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	snaps, err := r.listSnapshots(ctx, st.logTip, limit)
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	commits := make([]string, len(snaps))
	for i, s := range snaps {
		commits[i] = s.Commit
	}
	refMaps, err := r.snapshotRefsBatch(ctx, commits)
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	missing, err := r.missingObjects(ctx, refMaps...)
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	for i := range snaps {
		snaps[i].Expired = anyMissing(refMaps[i], missing)
	}
	return snaps, nil
}

// RefsAt returns the live ref map as it was at time t: the map of the
// newest snapshot dated at or before t, with that snapshot.
func (r *Repo) RefsAt(ctx context.Context, t time.Time) (RefMap, Snapshot, error) {
	st, err := r.readState(ctx)
	if err != nil {
		return RefMap{}, Snapshot{}, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	snaps, err := r.listSnapshots(ctx, st.logTip, 0)
	if err != nil {
		return RefMap{}, Snapshot{}, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	// Dates strictly decrease along the list, so the first match is it.
	i := sort.Search(len(snaps), func(i int) bool { return !snaps[i].Time.After(t) })
	if i == len(snaps) {
		return RefMap{}, Snapshot{}, ErrBeforeFirstSnapshot
	}
	snap := snaps[i]
	refs, err := r.snapshotRefs(ctx, snap.Commit)
	if err != nil {
		return RefMap{}, Snapshot{}, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	missing, err := r.missingObjects(ctx, refs)
	if err != nil {
		return RefMap{}, Snapshot{}, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	snap.Expired = anyMissing(refs, missing)
	return refs, snap, nil
}

// snapshotRefsBatch reads the ref maps of many snapshot commits with one
// `cat-file --batch`.
func (r *Repo) snapshotRefsBatch(ctx context.Context, commits []string) ([]RefMap, error) {
	if len(commits) == 0 {
		return nil, nil
	}
	var in bytes.Buffer
	for _, c := range commits {
		in.WriteString(c + ":refs\n")
	}
	res, err := r.store.git.Run(ctx, gitx.Cmd{
		Dir:       r.dir,
		Args:      []string{"cat-file", "--batch"},
		Stdin:     &in,
		MaxStdout: maxBatchOutput,
	})
	if err != nil {
		return nil, fmt.Errorf("read snapshots: %w", err)
	}
	out := res.Stdout
	refMaps := make([]RefMap, 0, len(commits))
	for _, c := range commits {
		// Each object is "<oid> <type> <size>\n<contents>\n".
		header, rest, ok := bytes.Cut(out, []byte{'\n'})
		fields := strings.Fields(string(header))
		if !ok || len(fields) != 3 || fields[1] != "blob" {
			return nil, fmt.Errorf("read snapshot %s: unexpected cat-file header %q", c, header)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || size >= len(rest) {
			return nil, fmt.Errorf("read snapshot %s: unexpected cat-file size %q", c, fields[2])
		}
		m, err := ParseRefMap(rest[:size])
		if err != nil {
			return nil, fmt.Errorf("read snapshot %s: %w", c, err)
		}
		refMaps = append(refMaps, m)
		out = rest[size+1:]
	}
	return refMaps, nil
}

// missingObjects returns the tips of the given maps that are not in the
// object database, using one `cat-file --batch-check`.
func (r *Repo) missingObjects(ctx context.Context, maps ...RefMap) (map[string]bool, error) {
	seen := map[string]bool{}
	var in bytes.Buffer
	for _, m := range maps {
		for _, oid := range m.Refs {
			if !seen[oid] {
				seen[oid] = true
				in.WriteString(oid)
				in.WriteByte('\n')
			}
		}
	}
	missing := map[string]bool{}
	if in.Len() == 0 {
		return missing, nil
	}
	res, err := r.store.git.Run(ctx, gitx.Cmd{
		Dir:       r.dir,
		Args:      []string{"cat-file", "--batch-check=%(objectname) %(objecttype)"},
		Stdin:     &in,
		MaxStdout: maxBatchOutput,
	})
	if err != nil {
		return nil, fmt.Errorf("check objects: %w", err)
	}
	for line := range strings.SplitSeq(string(res.Stdout), "\n") {
		if oid, ok := strings.CutSuffix(line, " missing"); ok {
			missing[oid] = true
		}
	}
	return missing, nil
}

func anyMissing(m RefMap, missing map[string]bool) bool {
	for _, oid := range m.Refs {
		if missing[oid] {
			return true
		}
	}
	return false
}

func sortArchives(a []ArchiveRef) {
	sort.Slice(a, func(i, j int) bool {
		if !a[i].Time.Equal(a[j].Time) {
			return a[i].Time.Before(a[j].Time)
		}
		return a[i].Ref < a[j].Ref
	})
}
