package mirror

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// noise is content that does not compress: it takes its size on disk.
func noise(seed uint64, size int) string {
	rnd := rand.New(rand.NewPCG(seed, 1))
	b := make([]byte, size)
	for i := range b {
		b[i] = byte(rnd.Uint32())
	}
	return string(b)
}

// commitTree adds a commit holding exactly files to a branch, on the given
// parents instead of the branch's tip when there are any.
func commitTree(u *fakeupstream.Repo, branch string, files map[string]string, parents ...string) string {
	var tree strings.Builder
	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&tree, "100644 blob %s\t%s\n", u.GitInput([]byte(files[name]), "hash-object", "-w", "--stdin"), name)
	}
	ref := "refs/heads/" + branch
	if tip := u.Rev(ref); len(parents) == 0 && tip != "" {
		parents = []string{tip}
	}
	args := []string{"commit-tree", u.GitInput([]byte(tree.String()), "mktree"), "-m", "x"}
	for _, p := range parents {
		if p != "" {
			args = append(args, "-p", p)
		}
	}
	sha := u.Git(args...)
	u.SetRef(ref, sha)
	return sha
}

// attachment recognises "attach <key>"; every key ending in "s" is shared.
func attachment(content []byte) (Attachment, bool) {
	key, ok := strings.CutPrefix(string(content), "attach ")
	return Attachment{Key: key, Size: 1000 + int64(len(key)), Shared: strings.HasSuffix(key, "s")}, ok
}

var usageOptions = UsageOptions{Attachment: attachment, AttachmentLimit: 100}

func (e *env) usage(r *Repo, opts UsageOptions) Usage {
	e.t.Helper()
	u, err := r.Usage(context.Background(), opts)
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

// reach asks git, without leaving anything out, what the tips reach: the
// size on disk by object, and the attachments.
func (e *env) reach(r *Repo, tips []string) (map[string]int64, map[string]Attachment) {
	e.t.Helper()
	objects, attached := map[string]int64{}, map[string]Attachment{}
	if len(tips) == 0 {
		return objects, attached
	}
	ctx := context.Background()
	list, err := r.gitInput(ctx, []byte(strings.Join(tips, "\n")+"\n"), "rev-list", "--objects", "--no-object-names", "--stdin")
	if err != nil {
		e.t.Fatal(err)
	}
	out, err := r.gitInput(ctx, list, "cat-file", "--batch-check=%(objectname) %(objecttype) %(objectsize) %(objectsize:disk)")
	if err != nil {
		e.t.Fatal(err)
	}
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		objects[f[0]], _ = strconv.ParseInt(f[3], 10, 64)
		if len(f[2]) < 3 && f[1] == "blob" {
			if a, ok := attachment([]byte(e.mustRun(r, "cat-file", "blob", f[0]))); ok {
				attached[a.Key] = a
			}
		}
	}
	return objects, attached
}

func sum(m map[string]int64) (n int64) {
	for _, v := range m {
		n += v
	}
	return n
}

// assertUsage checks a measurement against one made the plain way: the set of
// objects of every snapshot, compared with every other.
func (e *env) assertUsage(r *Repo, u Usage) {
	e.t.Helper()
	ctx := context.Background()
	st, err := r.readState(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	live, liveAttached := e.reach(r, mapTips(st.live))
	if u.Live != sum(live) {
		e.t.Errorf("live = %d, want %d", u.Live, sum(live))
	}
	retained := map[string]int64{}
	until := map[string]int64{}
	for _, a := range st.archives {
		objects, _ := e.reach(r, []string{a.OID})
		for oid, size := range objects {
			if _, ok := live[oid]; !ok {
				retained[oid], until[oid] = size, max(until[oid], a.TS)
			}
		}
	}
	if u.Retained != sum(retained) {
		e.t.Errorf("retained = %d, want %d", u.Retained, sum(retained))
	}
	snaps, refMaps, err := r.snapshots(ctx, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	if len(snaps) != len(u.Snapshots) || u.Logged != len(snaps) {
		e.t.Fatalf("%d snapshots of %d, want %d", len(u.Snapshots), u.Logged, len(snaps))
	}
	sets, attached := make([]map[string]int64, len(snaps)), make([]map[string]Attachment, len(snaps))
	holders, attachers := map[string]int{}, map[string]int{}
	inSnapshot := map[string]bool{}
	for i, s := range snaps {
		if s.Expired {
			continue
		}
		sets[i], attached[i] = e.reach(r, mapTips(refMaps[i].Refs))
		for oid := range sets[i] {
			holders[oid]++
		}
		for key := range attached[i] {
			attachers[key]++
		}
		for _, oid := range refMaps[i].Refs {
			inSnapshot[oid] = true
		}
	}
	for _, a := range st.archives {
		if !inSnapshot[a.OID] {
			objects, keys := e.reach(r, []string{a.OID})
			for oid := range objects {
				holders[oid] += 2
			}
			for key := range keys {
				attachers[key] += 2
			}
		}
	}
	for i, got := range u.Snapshots {
		want := SnapshotUsage{Time: snaps[i].Time, Expired: snaps[i].Expired, Referenced: sum(sets[i])}
		for oid, size := range sets[i] {
			if _, ok := live[oid]; ok {
				continue
			}
			if holders[oid] == 1 {
				want.Exclusive += size
			}
			if at := time.Unix(until[oid], 0).UTC(); want.ArchivedAt.IsZero() || at.Before(want.ArchivedAt) {
				want.ArchivedAt = at
			}
		}
		for key, a := range attached[i] {
			if _, ok := liveAttached[key]; !ok && attachers[key] == 1 && !a.Shared {
				want.AttachedExclusive += a.Size
			}
		}
		// Attached leaves out what all have; compare differences.
		want.Attached = got.Attached
		if got != want {
			e.t.Errorf("snapshot %d:\n got %+v\nwant %+v", i, got, want)
		}
		all := func(m map[string]Attachment) (n int64) {
			for _, a := range m {
				n += a.Size
			}
			return n
		}
		if !got.Expired && !u.Snapshots[0].Expired &&
			got.Attached-u.Snapshots[0].Attached != all(attached[i])-all(attached[0]) {
			e.t.Errorf("snapshot %d: attached %d, newest %d; want %d and %d apart from a common part",
				i, got.Attached, u.Snapshots[0].Attached, all(attached[i]), all(attached[0]))
		}
	}
}

// Random histories measured the fast way and the plain way.
func TestUsageMatchesPlainCount(t *testing.T) {
	for seed := range uint64(6) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			e := newEnv(t)
			rnd := rand.New(rand.NewPCG(seed, 2))
			r, u := e.repo(1), e.up.Create("w")
			files := func() map[string]string {
				// Few contents, so that old ones come back.
				out := map[string]string{}
				for _, name := range []string{"a", "b", "c"} {
					out[name] = noise(rnd.Uint64N(6), 300)
				}
				out["p"] = "attach " + []string{"k", "l", "ms", "n"}[rnd.IntN(4)]
				return out
			}
			commitTree(u, "main", files())
			commitTree(u, "main", files())
			e.sync(r, u)
			for range 12 {
				branches := slices.Sorted(maps.Keys(u.Refs()))
				branch := strings.TrimPrefix(branches[rnd.IntN(len(branches))], "refs/heads/")
				switch rnd.IntN(8) {
				case 0, 1:
					commitTree(u, branch, files())
				case 2: // rewrite the last commit
					commitTree(u, branch, files(), u.Rev("refs/heads/"+branch+"^"))
				case 3: // unrelated history
					commitTree(u, branch, files(), "")
				case 4:
					u.SetRef("refs/heads/side"+strconv.Itoa(rnd.IntN(3)), u.Rev("refs/heads/"+branch))
				case 5: // rename
					u.SetRef("refs/heads/renamed", u.Rev("refs/heads/"+branch))
					fallthrough
				case 6:
					if len(u.Refs()) > 1 {
						u.DeleteRef("refs/heads/" + branch)
					}
				case 7: // merge
					commitTree(u, branch, files(), u.Rev("refs/heads/"+branch), u.Rev(branches[0]))
				}
				e.sync(r, u)
			}
			e.assertUsage(r, e.usage(r, usageOptions))
			// Expire about half of the archive.
			if _, err := r.ExpireArchive(context.Background(), e.clock.Now().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
			e.assertUsage(r, e.usage(r, usageOptions))
		})
	}
}

// Three snapshots that share a history: what one alone holds is its size,
// and that is what retention frees.
func TestUsageOfKnownSizes(t *testing.T) {
	const kib = 1024
	e := newEnv(t)
	r, u := e.repo(1), e.up.Create("w")
	if got := e.usage(r, usageOptions); got.Live != 0 || got.Retained != 0 || len(got.Snapshots) != 0 || got.Disk == 0 {
		t.Fatalf("an empty repository: %+v", got)
	}
	base := commitTree(u, "main", map[string]string{"base": noise(1, 200*kib)})
	e.sync(r, u)
	if got := e.usage(r, usageOptions); len(got.Snapshots) != 1 || got.Snapshots[0].Referenced != got.Live || got.Live < 200*kib || got.Live > 201*kib {
		t.Fatalf("one snapshot: %+v", got)
	}
	commitTree(u, "main", map[string]string{"base": noise(1, 200*kib), "big": noise(2, 100*kib), "p": "attach k"})
	e.sync(r, u)
	commitTree(u, "main", map[string]string{"base": noise(1, 200*kib), "small": noise(3, 10*kib), "p": "attach shares"}, base)
	e.sync(r, u)
	rewritten := e.clock.Now()
	commitTree(u, "main", map[string]string{"base": noise(1, 200*kib), "small": noise(4, 5*kib)}, base)
	e.sync(r, u)

	near := func(what string, got int64, wantKiB int64) {
		t.Helper()
		if got < wantKiB*kib || got > (wantKiB+1)*kib {
			t.Errorf("%s = %d bytes, want %d KiB and little more", what, got, wantKiB)
		}
	}
	got := e.usage(r, usageOptions)
	e.assertUsage(r, got)
	near("live", got.Live, 205)
	near("retained", got.Retained, 110)
	for i, want := range []struct{ referenced, exclusive, attached int64 }{{205, 0, 0}, {210, 10, 0}, {300, 100, 1001}, {200, 0, 0}} {
		near(fmt.Sprintf("snapshot %d references", i), got.Snapshots[i].Referenced, want.referenced)
		near(fmt.Sprintf("snapshot %d alone holds", i), got.Snapshots[i].Exclusive, want.exclusive)
		if n := got.Snapshots[i].AttachedExclusive; n != want.attached {
			t.Errorf("snapshot %d alone holds %d attached bytes, want %d", i, n, want.attached)
		}
	}
	slices.Sort(got.RetainedKeys)
	if got.Attached != 1001+1006 || !slices.Equal(got.RetainedKeys, []string{"k", "shares"}) {
		t.Errorf("attachments: %d bytes, retained %v", got.Attached, got.RetainedKeys)
	}
	if at := got.Snapshots[2].ArchivedAt; !at.Equal(rewritten) {
		t.Errorf("snapshot 2 is held until its archive ref of %v expires, want %v", at, rewritten)
	}

	res, err := r.ExpireArchive(context.Background(), rewritten.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if res.ReclaimedBytes < 100*kib {
		t.Errorf("the directory shrank by %d bytes", res.ReclaimedBytes)
	}
	after := e.usage(r, usageOptions)
	e.assertUsage(r, after)
	// The repack that frees it stores the rest a few bytes better or worse.
	if freed := got.Retained - after.Retained; freed < got.Snapshots[2].Exclusive-kib || freed > got.Snapshots[2].Exclusive+kib {
		t.Errorf("retention freed %d bytes, the snapshot said %d", freed, got.Snapshots[2].Exclusive)
	}
	if !after.Snapshots[2].Expired || after.Snapshots[2].Referenced != 0 {
		t.Errorf("after it expired: %+v", after.Snapshots[2])
	}
}

// With too much between the snapshots only the totals are given.
func TestUsageUnattributed(t *testing.T) {
	e := newEnv(t)
	r, u := e.repo(1), e.up.Create("w")
	commitTree(u, "main", map[string]string{"a": noise(1, 2000)})
	e.sync(r, u)
	commitTree(u, "main", map[string]string{"a": noise(2, 3000)}, "")
	e.sync(r, u)
	want := e.usage(r, UsageOptions{})
	got := e.usage(r, UsageOptions{maxObjects: 1})
	if !got.Unattributed || got.Live != want.Live || got.Retained != want.Retained || want.Retained < 2000 ||
		len(got.Snapshots) != 2 || got.Snapshots[0].Referenced != 0 {
		t.Errorf("over the bound: %+v\nwithin it: %+v", got, want)
	}
}

// Of a long log only the newest snapshots are measured. What the oldest of
// them shares with the one before is not its own.
func TestUsageOfTheNewestSnapshots(t *testing.T) {
	e := newEnv(t)
	r, u := e.repo(1), e.up.Create("w")
	files := map[string]string{}
	for i, size := range []int{1000, 40_000, 10_000} { // each keeps what was there
		files[strconv.Itoa(i)] = noise(uint64(i), size)
		commitTree(u, "main", files)
		e.sync(r, u)
	}
	commitTree(u, "main", map[string]string{"new": noise(9, 5000)}, "")
	e.sync(r, u)
	all, got := e.usage(r, UsageOptions{}), e.usage(r, UsageOptions{maxSnapshots: 2})
	if got.Logged != 4 || !slices.Equal(got.Snapshots, all.Snapshots[:2]) || got.Live != all.Live || got.Retained != all.Retained {
		t.Errorf("the newest two: %+v\nall: %+v", got, all)
	}
	if own := got.Snapshots[1].Exclusive; own < 10_000 || own > 11_000 {
		t.Errorf("the oldest measured one alone holds %d bytes, want 10000 and little more", own)
	}
}

func TestUsageKey(t *testing.T) {
	e := newEnv(t)
	r, u := e.repo(1), e.up.Create("w")
	ctx := context.Background()
	var keys []string
	note := func() {
		t.Helper()
		key, err := r.UsageKey(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if again, err := r.UsageKey(ctx); err != nil || again != key || slices.Contains(keys, key) {
			t.Errorf("key %d = %q, then %q, %v; before %q", len(keys), key, again, err, keys)
		}
		keys = append(keys, key)
	}
	note()
	u.Commit("main", "one")
	e.sync(r, u)
	note()
	u.ForcePush("main", "two")
	e.sync(r, u)
	note()
	if _, err := r.ExpireArchive(ctx, e.clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	note()
}

func TestUsageGraphRefusesDamage(t *testing.T) {
	for name, content := range map[string]string{"tree": "100644 name", "commit": "tree nonsense\n"} {
		if err := (&usageGraph{nodes: make([]usageNode, 1)}).read(0, name, []byte(content), UsageOptions{}); err == nil {
			t.Errorf("read a damaged %s", name)
		}
	}
	// A submodule's commit is another repository's, even if it is here too.
	var id objectID
	g := &usageGraph{index: map[objectID]int32{id: 0}, nodes: make([]usageNode, 1)}
	tree := append([]byte("160000 sub\x00"), id[:]...)
	if err := g.read(0, "tree", bytes.Clone(tree), UsageOptions{}); err != nil || len(g.edges) != 0 {
		t.Errorf("a submodule: %v, %d links", err, len(g.edges))
	}
}
