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
func (r *Repo) listSnapshots(ctx context.Context, tip string, limit int, filter ...string) ([]Snapshot, error) {
	if tip == "" {
		return nil, nil
	}
	args := []string{"log", "-z", "--format=%H %ct%n%B"}
	if limit > 0 {
		args = append(args, "-n", strconv.Itoa(limit))
	}
	args = append(args, filter...)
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

// logTipOID resolves the snapshot log ref; "" when there is no log yet.
func (r *Repo) logTipOID(ctx context.Context) (string, error) {
	out, err := r.git(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", logRef+"^{commit}")
	switch {
	case err == nil:
		return strings.TrimSpace(string(out)), nil
	case gitx.ExitCode(err) == 1: // --quiet --verify: the ref does not exist
		return "", nil
	}
	return "", fmt.Errorf("resolve snapshot log: %w", err)
}

// Mirrored reports whether the repository holds what a completed sync
// left: lastSuccess, the time the state DB has for its last successful sync,
// is set, or there is a snapshot log. A repository that was created for a
// first sync that has not succeeded yet is neither, and must not be served
// as if upstream were empty. (One that is empty upstream has no log either,
// since no ref was ever observed, but its sync is recorded; one whose state
// row was lost has its log.)
func (r *Repo) Mirrored(ctx context.Context, lastSuccess time.Time) (bool, error) {
	if !lastSuccess.IsZero() {
		return true, nil
	}
	tip, err := r.logTipOID(ctx)
	return tip != "", err
}

// Snapshots lists the snapshot log, newest first, at most limit entries
// (0: all). With a limit, git stops walking the log after that many
// commits. Every entry is listed even when retention has removed its
// objects; those are marked Expired.
func (r *Repo) Snapshots(ctx context.Context, limit int) ([]Snapshot, error) {
	snaps, _, err := r.snapshots(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	return snaps, nil
}

// snapshots returns log entries with their ref maps, in the same order.
func (r *Repo) snapshots(ctx context.Context, limit int, filter ...string) ([]Snapshot, []RefMap, error) {
	tip, err := r.logTipOID(ctx)
	if err != nil {
		return nil, nil, err
	}
	snaps, err := r.listSnapshots(ctx, tip, limit, filter...)
	if err != nil {
		return nil, nil, err
	}
	commits := make([]string, len(snaps))
	for i, s := range snaps {
		commits[i] = s.Commit
	}
	refMaps, err := r.snapshotRefsBatch(ctx, commits)
	if err != nil {
		return nil, nil, err
	}
	missing, err := r.missingObjects(ctx, refMaps...)
	if err != nil {
		return nil, nil, err
	}
	for i := range snaps {
		snaps[i].Expired = anyMissing(refMaps[i], missing)
	}
	return snaps, refMaps, nil
}

// maxGitTime is the last second of the year 9999, the latest time RefsAt
// passes to git.
const maxGitTime = 253402300799

// RefsAt returns the live ref map as it was at time t: the map of the
// newest snapshot dated at or before t, with that snapshot. Git walks the
// log from its tip only as far as that snapshot.
func (r *Repo) RefsAt(ctx context.Context, t time.Time) (RefMap, Snapshot, error) {
	// Git's date parser takes "@<seconds> +0000" only for a non-negative
	// number it can represent; anything else it silently reads as "now",
	// which would answer with the newest snapshot. No snapshot predates
	// 1970, and none postdates maxGitTime.
	unix := t.Unix()
	if unix < 0 {
		return RefMap{}, Snapshot{}, ErrBeforeFirstSnapshot
	}
	unix = min(unix, maxGitTime)
	// Commit dates strictly increase along the log, so the first commit
	// git finds at or before t is the newest such. Snapshot times are whole
	// seconds, so truncating t loses nothing.
	snaps, refMaps, err := r.snapshots(ctx, 1, "--before=@"+strconv.FormatInt(unix, 10)+" +0000")
	if err != nil {
		return RefMap{}, Snapshot{}, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	if len(snaps) == 0 {
		return RefMap{}, Snapshot{}, ErrBeforeFirstSnapshot
	}
	return refMaps[0], snaps[0], nil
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
