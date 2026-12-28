package mirror

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

const (
	// maxUsageSnapshots is how many snapshots, the newest ones, are measured
	// one by one, and maxUsageRefs how many refs all of them may name
	// together (minUsageSnapshots are measured whatever they name).
	maxUsageSnapshots = 500
	minUsageSnapshots = 20
	maxUsageRefs      = 500_000
	// maxUsageObjects bounds the objects that tell the snapshots of one
	// repository apart, which are held in memory.
	maxUsageObjects = 500_000
)

// Attachment is content outside of the repository that a file in it stands
// for: a Git LFS object.
type Attachment struct {
	// Key identifies it; the same content has the same key.
	Key  string
	Size int64
	// Shared is true when something else needs it as well, so that it stays
	// when this repository's last reference to it goes.
	Shared bool
}

// UsageOptions configures Repo.Usage.
type UsageOptions struct {
	// Attachment recognises the content of a small file that stands for
	// other content; nil when nothing does.
	Attachment func(content []byte) (Attachment, bool)
	// AttachmentLimit is the size such a file is smaller than.
	AttachmentLimit int64
	// maxObjects and maxSnapshots override maxUsageObjects and
	// maxUsageSnapshots in tests.
	maxObjects   int
	maxSnapshots int
}

// Usage is what a repository's data takes on disk. Objects count as they are
// stored: compressed, and as a delta where git made one.
type Usage struct {
	// Disk is the whole repository directory. It exceeds Live and Retained
	// by indexes, the snapshot log and objects not yet cleaned up.
	Disk int64
	// Live is what the live refs reach, Retained what only archive refs do.
	Live     int64
	Retained int64
	// Logged is the length of the snapshot log. Snapshots are its newest
	// entries, newest first.
	Logged    int
	Snapshots []SnapshotUsage
	// Unattributed is true when so much history separates the snapshots
	// that it was not attributed to them: they have no figures then, nor
	// are there any on attachments.
	Unattributed bool
	// Attached sums up the attachments that are not in every snapshot, and
	// RetainedKeys names those of them no live ref reaches.
	Attached     int64
	RetainedKeys []string
}

// SnapshotUsage is what one snapshot holds.
type SnapshotUsage struct {
	Time time.Time
	// Expired: retention has removed a part of it. It has no figures.
	Expired bool
	// Referenced is everything reachable from the snapshot's refs;
	// Exclusive the part neither a live ref, nor another snapshot, nor
	// another archive ref reaches: what is freed when it alone expires.
	Referenced int64
	Exclusive  int64
	// Attached and AttachedExclusive are the same for attachments. Attached
	// leaves out the ones that are in every snapshot.
	Attached          int64
	AttachedExclusive int64
	// ArchivedAt is the time of the archive ref whose expiry takes the
	// first part of the snapshot away; zero while live refs reach all of it.
	ArchivedAt time.Time
}

// UsageKey identifies the refs a measurement depends on: as long as it is the
// same, so is what Usage says of live and retained history.
func (r *Repo) UsageKey(ctx context.Context) (string, error) {
	st, err := r.settledState(ctx)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(st.live)) {
		_, _ = fmt.Fprintf(h, "%s %s\n", st.live[name], name)
	}
	for _, a := range st.archives {
		_, _ = fmt.Fprintf(h, "%s %s\n", a.OID, a.Ref)
	}
	_, _ = fmt.Fprintf(h, "%s\n", st.logTip)
	return hex.EncodeToString(h.Sum(nil)[:16]), nil
}

// settledState reads the refs under the repository mutex, so that no apply is
// half done in them.
func (r *Repo) settledState(ctx context.Context) (*refState, error) {
	unlock, err := r.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := r.readState(ctx)
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: %w", r.id, err)
	}
	return st, nil
}

// Usage measures the repository. It walks the whole history and can take
// minutes on a large one, so nothing may call it while a reader waits. It
// does not hold the repository mutex: a retention pass that removes objects
// meanwhile makes it fail, and it is to be asked again.
func (r *Repo) Usage(ctx context.Context, opts UsageOptions) (Usage, error) {
	u, err := r.usage(ctx, opts)
	if err != nil {
		return Usage{}, fmt.Errorf("mirror: measure repository %d: %w", r.id, err)
	}
	return u, nil
}

func (r *Repo) usage(ctx context.Context, opts UsageOptions) (u Usage, err error) {
	st, err := r.settledState(ctx)
	if err != nil {
		return u, err
	}
	if u.Disk, err = r.Size(); err != nil {
		return u, err
	}
	limit := min(max(maxUsageRefs/max(len(st.live), 1), minUsageSnapshots), maxUsageSnapshots)
	if opts.maxSnapshots > 0 {
		limit = opts.maxSnapshots
	}
	// One more: what the oldest measured one shares with it is not its own.
	snaps, refMaps, err := r.snapshots(ctx, limit+1)
	if err != nil {
		return u, err
	}
	if u.Logged = len(snaps); len(snaps) > limit {
		if u.Logged, err = r.countSnapshots(ctx, st.logTip); err != nil {
			return u, err
		}
	}
	for _, s := range snaps[:min(limit, len(snaps))] {
		u.Snapshots = append(u.Snapshots, SnapshotUsage{Time: s.Time, Expired: s.Expired})
	}

	live := slices.Collect(maps.Values(st.live))
	same := len(st.archives) == 0
	for i := range snaps {
		same = same && (snaps[i].Expired || maps.Equal(refMaps[i].Refs, st.live))
	}
	if same { // every snapshot is what is live
		if u.Live, err = r.diskUsage(ctx, live); err != nil {
			return u, err
		}
		for i := range u.Snapshots {
			if !u.Snapshots[i].Expired {
				u.Snapshots[i].Referenced = u.Live
			}
		}
		return u, nil
	}

	common := r.commonTips(ctx, snaps, refMaps, st.live)
	g, err := r.loadUsageGraph(ctx, common, allTips(st, snaps, refMaps), opts)
	if errors.Is(err, errTooManyObjects) {
		u.Unattributed = true
		return u, r.unattributed(ctx, &u, st, live)
	}
	if err != nil {
		return u, err
	}
	return u, g.attribute(ctx, &u, st, snaps, refMaps)
}

// unattributed fills in the totals without telling the snapshots apart.
func (r *Repo) unattributed(ctx context.Context, u *Usage, st *refState, live []string) (err error) {
	if u.Live, err = r.diskUsage(ctx, live); err != nil {
		return err
	}
	for _, a := range st.archives {
		live = append(live, a.OID)
	}
	all, err := r.diskUsage(ctx, live)
	u.Retained = max(all-u.Live, 0)
	return err
}

// allTips lists what every ref and every snapshot still whole points to.
func allTips(st *refState, snaps []Snapshot, refMaps []RefMap) []string {
	set := map[string]bool{}
	add := func(refs map[string]string) {
		for _, oid := range refs {
			set[oid] = true
		}
	}
	add(st.live)
	for _, a := range st.archives {
		set[a.OID] = true
	}
	for i, s := range snaps {
		if !s.Expired {
			add(refMaps[i].Refs)
		}
	}
	return slices.Sorted(maps.Keys(set))
}

// commonTips returns objects that every snapshot still whole reaches, and the
// live refs too. They need not be all there are: whatever else the snapshots
// have in common is only compared at a greater cost. It follows the refs of
// the oldest snapshot through the log: a fast-forward keeps what the ref
// pointed to, a rewrite what the old and the new history share.
func (r *Repo) commonTips(ctx context.Context, snaps []Snapshot, refMaps []RefMap, live map[string]string) []string {
	oldest := len(snaps) - 1
	for oldest >= 0 && snaps[oldest].Expired {
		oldest--
	}
	if oldest < 0 {
		return slices.Sorted(maps.Values(live))
	}
	common := maps.Clone(refMaps[oldest].Refs)
	for i := oldest; i >= 0; i-- {
		next, kinds := live, map[string]ChangeKind{}
		if i > 0 {
			next = refMaps[i-1].Refs
			for _, c := range snaps[i-1].Changes {
				kinds[c.Ref] = c.Kind
			}
		}
		common = r.keepCommon(ctx, common, refMaps[i].Refs, next, kinds)
	}
	tips := slices.Sorted(maps.Values(common))
	return slices.Compact(tips)
}

// keepCommon reduces common, keyed by the ref that reaches each object in
// prev, to what the refs of next reach too.
func (r *Repo) keepCommon(ctx context.Context, common, prev, next map[string]string, kinds map[string]ChangeKind) map[string]string {
	kept := make(map[string]string, len(common))
	var byTip map[string]string
	for ref, oid := range common {
		now, ok := next[ref]
		switch {
		case ok && (now == prev[ref] || kinds[ref] == KindUpdate):
			kept[ref] = oid
		case ok && strings.HasPrefix(ref, headsPrefix):
			if out, err := r.git(ctx, "merge-base", "--end-of-options", oid, now); err == nil {
				kept[ref] = strings.TrimSpace(string(out))
			}
		case !ok:
			if byTip == nil {
				byTip = make(map[string]string, len(next))
				for name, tip := range next {
					byTip[tip] = name
				}
			}
			// A renamed branch.
			if name, ok := byTip[prev[ref]]; ok && common[name] == "" && kept[name] == "" {
				kept[name] = oid
			}
		}
	}
	return kept
}

func (r *Repo) countSnapshots(ctx context.Context, tip string) (int, error) {
	out, err := r.git(ctx, "rev-list", "--count", "--end-of-options", tip)
	if err != nil {
		return 0, fmt.Errorf("count snapshots: %w", err)
	}
	return strconv.Atoi(strings.TrimSpace(string(out)))
}

// diskUsage sums up the objects reachable from tips as they are stored.
func (r *Repo) diskUsage(ctx context.Context, tips []string) (int64, error) {
	if len(tips) == 0 {
		return 0, nil
	}
	res, err := r.store.git.Run(ctx, gitx.Cmd{
		Dir: r.dir, Args: []string{"rev-list", "--objects", "--disk-usage", "--stdin"},
		Stdin: strings.NewReader(strings.Join(tips, "\n") + "\n"), Timeout: blobScanTimeout,
	})
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(res.Stdout)), 10, 64)
}

// eachObject calls fn with the fields `git cat-file --batch-check` prints, in
// the given format, of every object the revisions in revs reach.
func (r *Repo) eachObject(ctx context.Context, revs, format string, fn func(fields [][]byte) error) error {
	list := []string{"rev-list", "--objects", "--no-object-names", "--stdin"}
	return r.catObjects(ctx, revs, list, []string{"cat-file", "--batch-check=" + format, "--buffer"},
		func(out io.Reader) error {
			want := strings.Count(format, " ") + 1
			sc := bufio.NewScanner(out)
			for sc.Scan() {
				fields := bytes.Fields(sc.Bytes())
				if len(fields) != want || string(fields[1]) == "missing" {
					return errors.New("an object is gone")
				}
				if err := fn(fields); err != nil {
					return err
				}
			}
			return sc.Err()
		})
}
