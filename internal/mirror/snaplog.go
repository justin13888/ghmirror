package mirror

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// snapshotSubject is the first line of every snapshot commit message.
const snapshotSubject = "snapshot"

// logTip is the newest snapshot: what the log says the live map is.
type logTip struct {
	// oid is "" when the log does not exist yet.
	oid string
	// date is the commit date in Unix seconds; 0 without a log.
	date int64
	refs RefMap
}

// loadTip reads the snapshot at the given log tip. The result is cached by
// commit ID, so the steady state (nothing changed) runs no git here.
func (r *Repo) loadTip(ctx context.Context, oid string) (*logTip, error) {
	if oid == "" {
		return &logTip{refs: RefMap{Refs: map[string]string{}}}, nil
	}
	r.cacheMu.Lock()
	cached := r.tip
	r.cacheMu.Unlock()
	if cached != nil && cached.oid == oid {
		return cached, nil
	}
	out, err := r.git(ctx, "log", "-1", "--format=%ct", "--end-of-options", oid)
	if err != nil {
		return nil, fmt.Errorf("read snapshot log tip: %w", err)
	}
	date, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return nil, fmt.Errorf("read snapshot log tip: commit date: %w", err)
	}
	refs, err := r.snapshotRefs(ctx, oid)
	if err != nil {
		return nil, err
	}
	tip := &logTip{oid: oid, date: date, refs: refs}
	r.setTip(tip)
	return tip, nil
}

func (r *Repo) setTip(tip *logTip) {
	r.cacheMu.Lock()
	r.tip = tip
	r.cacheMu.Unlock()
}

// snapshotRefs reads the ref map recorded by one snapshot commit.
func (r *Repo) snapshotRefs(ctx context.Context, commit string) (RefMap, error) {
	out, err := r.git(ctx, "cat-file", "blob", commit+":refs")
	if err != nil {
		return RefMap{}, fmt.Errorf("read snapshot %s: %w", commit, err)
	}
	refs, err := ParseRefMap(out)
	if err != nil {
		return RefMap{}, fmt.Errorf("read snapshot %s: %w", commit, err)
	}
	return refs, nil
}

// reconcile is step 7 of the sync and the last step of recovery: append a
// snapshot when the live ref map differs from the log tip. It returns the
// new commit, or "" when the log was already current. The caller holds the
// repository mutex.
func (r *Repo) reconcile(ctx context.Context, st *refState, hints []Change) (string, error) {
	tip, err := r.loadTip(ctx, st.logTip)
	if err != nil {
		return "", err
	}
	live := st.liveMap()
	if live.Equal(tip.refs) {
		return "", nil
	}
	changes, err := r.diff(ctx, tip.refs.Refs, live.Refs, hints)
	if err != nil {
		return "", err
	}
	// The archive ref of a discarded tip is the one for the same name and
	// tip that no snapshot mentions yet; the newest if there are several.
	unlogged, err := r.unloggedArchives(ctx, st, changes)
	if err != nil {
		return "", err
	}
	for i := range changes {
		c := &changes[i]
		var best int64 = -1
		for _, a := range unlogged {
			if a.TS > best && a.Name == c.Ref && a.OID == c.Old {
				best, c.Archive = a.TS, a.Ref
			}
		}
	}

	// Strictly after the parent, whatever the clock says.
	date := max(r.store.clock.Now().Unix(), tip.date+1)
	commit, err := r.writeSnapshot(ctx, tip.oid, live, changes, date)
	if err != nil {
		return "", fmt.Errorf("append snapshot: %w", err)
	}
	r.setTip(&logTip{oid: commit, date: date, refs: live})
	r.store.metrics.SnapshotAppends.Inc()
	return commit, nil
}

// writeSnapshot builds the snapshot commit with plumbing and moves
// refs/ghmirror/log to it, checking that the log tip is still the parent.
func (r *Repo) writeSnapshot(ctx context.Context, parent string, refs RefMap, changes []Change, date int64) (string, error) {
	blob, err := r.gitInput(ctx, refs.Encode(), "hash-object", "-w", "-t", "blob", "--stdin")
	if err != nil {
		return "", err
	}
	blobOID := strings.TrimSpace(string(blob))
	tree, err := r.gitInput(ctx, []byte("100644 blob "+blobOID+"\trefs\n"), "mktree")
	if err != nil {
		return "", err
	}
	treeOID := strings.TrimSpace(string(tree))

	var msg strings.Builder
	msg.WriteString(snapshotSubject + "\n")
	if len(changes) > 0 {
		msg.WriteByte('\n')
		for _, c := range changes {
			msg.WriteString(c.String())
			msg.WriteByte('\n')
		}
	}
	args := []string{"commit-tree", treeOID}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	when := "@" + strconv.FormatInt(date, 10) + " +0000"
	res, err := r.store.git.Run(ctx, gitx.Cmd{
		Dir:   r.dir,
		Args:  args,
		Stdin: strings.NewReader(msg.String()),
		Env:   []string{"GIT_AUTHOR_DATE=" + when, "GIT_COMMITTER_DATE=" + when},
	})
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(res.Stdout))

	var batch refBatch
	if parent == "" {
		batch.create(logRef, commit)
	} else {
		batch.update(logRef, commit, parent)
	}
	if err := r.updateRefs(ctx, &batch); err != nil {
		return "", err
	}
	return commit, nil
}

// maxGrepPatterns bounds the argv of the log search in unloggedArchives;
// with more candidates the whole log is read instead.
const maxGrepPatterns = 64

// unloggedArchives returns the archive refs that hold the old tip of one of
// the given discarding changes and are not named by any snapshot. Such a
// ref was written by an apply whose change to the live ref has not been
// logged: either it is being logged right now, or the apply was interrupted
// before the live ref moved. A ref that a snapshot names is history and is
// never replaced, even when the same tip is discarded from the same ref
// again later.
func (r *Repo) unloggedArchives(ctx context.Context, st *refState, changes []Change) ([]archiveRef, error) {
	discarded := map[changeKey]bool{}
	for _, c := range changes {
		if c.needsArchive() {
			discarded[changeKey{ref: c.Ref, old: c.Old}] = true
		}
	}
	var candidates []archiveRef
	for _, a := range st.archives {
		if discarded[changeKey{ref: a.Name, old: a.OID}] {
			candidates = append(candidates, a)
		}
	}
	if len(candidates) == 0 || st.logTip == "" {
		return candidates, nil
	}
	args := []string{"log", "-z", "--format=%B"}
	if len(candidates) <= maxGrepPatterns {
		args = append(args, "--fixed-strings")
		for _, a := range candidates {
			args = append(args, "--grep="+a.Ref)
		}
	}
	args = append(args, "--end-of-options", st.logTip)
	res, err := r.store.git.Run(ctx, gitx.Cmd{Dir: r.dir, Args: args, MaxStdout: maxBatchOutput})
	if err != nil {
		return nil, fmt.Errorf("search snapshot log: %w", err)
	}
	logged := map[string]bool{}
	for line := range strings.SplitSeq(strings.ReplaceAll(string(res.Stdout), "\x00", "\n"), "\n") {
		if c, ok := parseChange(line); ok && c.Archive != "" {
			logged[c.Archive] = true
		}
	}
	var unlogged []archiveRef
	for _, a := range candidates {
		if !logged[a.Ref] {
			unlogged = append(unlogged, a)
		}
	}
	return unlogged, nil
}
