package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBrowseLog(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u := e.up.Create("r")
	r := e.repo(1)
	const n = MaxLogPage + 5
	var oids []string // newest first
	for i := range n {
		oids = append([]string{u.Commit("main", fmt.Sprintf("commit %d", i))}, oids...)
	}
	e.sync(r, u)
	tip := oids[0]

	page := func(skip, limit int) []string {
		t.Helper()
		commits, err := r.Log(ctx, tip, skip, limit)
		if err != nil {
			t.Fatalf("Log(skip %d, limit %d): %v", skip, limit, err)
		}
		got := make([]string, len(commits))
		for i, c := range commits {
			got[i] = c.OID
		}
		return got
	}
	if got := page(0, 10); !slices.Equal(got, oids[:10]) {
		t.Errorf("first page = %v", got)
	}
	if got := page(10, 10); !slices.Equal(got, oids[10:20]) {
		t.Errorf("second page = %v", got)
	}
	if got := page(n-3, 10); !slices.Equal(got, oids[n-3:]) {
		t.Errorf("last page = %v", got)
	}
	if got := page(n, 10); len(got) != 0 {
		t.Errorf("page past the end = %v", got)
	}
	// Clamping: never unbounded, never negative.
	if got := page(0, 1<<30); len(got) != MaxLogPage {
		t.Errorf("huge limit returned %d commits, want %d", len(got), MaxLogPage)
	}
	if got := page(-5, 0); !slices.Equal(got, oids[:1]) {
		t.Errorf("limit 0, negative skip = %v", got)
	}
	if got := page(1<<40, 10); len(got) != 0 {
		t.Errorf("huge skip = %v", got)
	}

	commits, err := r.Log(ctx, tip, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	c := commits[0]
	if !strings.HasPrefix(c.Subject, fmt.Sprintf("commit %d", n-1)) || c.Body != "" || len(c.Parents) != 1 || c.Parents[0] != oids[1] ||
		c.AuthorName != "ghmirror" || c.AuthorEmail != "ghmirror@localhost" || c.CommitterName != "ghmirror" ||
		c.AuthorTime.IsZero() || c.CommitTime.IsZero() || !validSHA(c.Tree) {
		t.Errorf("commit = %+v", c)
	}
	for commit, want := range map[string]error{"main": ErrInvalid, "--all": ErrInvalid, strings.Repeat("0", 40): ErrNotFound} {
		if _, err := r.Log(ctx, commit, 0, 10); !errors.Is(err, want) {
			t.Errorf("Log(%q) = %v, want %v", commit, err, want)
		}
	}
}

func TestBrowseCommitAndDiff(t *testing.T) {
	f := newBrowseFixture(t)
	ctx := context.Background()

	root, err := f.r.Commit(ctx, f.root)
	if err != nil {
		t.Fatal(err)
	}
	if root.OID != f.root || len(root.Parents) != 0 || root.Subject != "root commit" ||
		root.Body != "First body line.\n\nSecond paragraph." || root.AuthorEmail != "ghmirror@localhost" || root.CommitTime.IsZero() {
		t.Errorf("root commit = %+v", root)
	}
	tip, err := f.r.Commit(ctx, f.u.Rev("refs/tags/v1")) // a tag object peels
	if err != nil || tip.OID != f.tip || tip.Subject != "second <b>commit</b>" || !slices.Equal(tip.Parents, []string{f.root}) {
		t.Errorf("tip commit = %+v, %v", tip, err)
	}
	blob := f.e.mustRun(f.r, "rev-parse", f.tip+":README.md")
	for oid, want := range map[string]error{"main": ErrInvalid, "-p": ErrInvalid, blob: ErrNotFound, strings.Repeat("0", 40): ErrNotFound} {
		if _, err := f.r.Commit(ctx, oid); !errors.Is(err, want) {
			t.Errorf("Commit(%q) = %v, want %v", oid, err, want)
		}
		if _, err := f.r.Diff(ctx, oid, 0, 0); !errors.Is(err, want) {
			t.Errorf("Diff(%q) = %v, want %v", oid, err, want)
		}
	}

	// An ordinary commit: against its parent.
	d, err := f.r.Diff(ctx, f.tip, 0, 0)
	if err != nil || d.Truncated {
		t.Fatalf("Diff(tip) = truncated %v, %v", d.Truncated, err)
	}
	patch := string(d.Patch)
	for _, want := range []string{"diff --git a/big.txt b/big.txt", "-line 000001 ", "+LINE 000001 ", "+++ b/src/new.go", "+package main // new"} {
		if !strings.Contains(patch, want) {
			t.Errorf("patch lacks %q", want)
		}
	}
	if strings.Contains(patch, "README.md") || strings.Contains(patch, f.tip) {
		t.Error("patch mentions an unchanged file or the commit ID line")
	}

	// A root commit: against the empty tree, far beyond a small cap.
	full, err := f.r.Diff(ctx, f.root, 8<<20, time.Minute)
	if err != nil || full.Truncated || !bytes.Contains(full.Patch, []byte("+++ b/README.md")) || len(full.Patch) < 100<<10 {
		t.Fatalf("Diff(root) = %d bytes, truncated %v, %v", len(full.Patch), full.Truncated, err)
	}
	for _, limit := range []int64{1, 100, 1000, 50000} {
		cut, err := f.r.Diff(ctx, f.root, limit, time.Minute)
		if err != nil || !cut.Truncated || int64(len(cut.Patch)) > limit {
			t.Fatalf("Diff capped at %d = %d bytes, truncated %v, %v", limit, len(cut.Patch), cut.Truncated, err)
		}
		if len(cut.Patch) > 0 && cut.Patch[len(cut.Patch)-1] != '\n' {
			t.Errorf("patch capped at %d does not end at a line boundary", limit)
		}
		if !bytes.HasPrefix(full.Patch, cut.Patch) {
			t.Errorf("patch capped at %d is not a prefix of the whole patch", limit)
		}
	}
	// A cap exactly the size of the patch does not truncate.
	if exact, err := f.r.Diff(ctx, f.root, int64(len(full.Patch)), time.Minute); err != nil || exact.Truncated || !bytes.Equal(exact.Patch, full.Patch) {
		t.Errorf("Diff at the exact size: truncated %v, %v", exact.Truncated, err)
	}

	// The time cap: an expired deadline yields a truncated result (or, if
	// git won the race, the whole one), never an error and never a hang.
	timed, err := f.r.Diff(ctx, f.root, 8<<20, time.Nanosecond)
	if err != nil || (!timed.Truncated && !bytes.Equal(timed.Patch, full.Patch)) || !bytes.HasPrefix(full.Patch, timed.Patch) {
		t.Errorf("Diff with a 1ns timeout = %d bytes, truncated %v, %v", len(timed.Patch), timed.Truncated, err)
	}
	// The caller going away is an error, not a truncated diff.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.r.Diff(cancelled, f.root, 8<<20, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("Diff with a cancelled context = %v", err)
	}
}

func TestBrowseMergeDiff(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u := e.up.Create("r")
	r := e.repo(1)
	base := commitFiles(u, "main", "base", map[string]string{"a": "a\n"})
	u.SetRef("refs/heads/side", base)
	ours := commitFiles(u, "main", "ours", map[string]string{"a": "a\n", "ours": "o\n"})
	theirs := commitFiles(u, "side", "theirs", map[string]string{"a": "a\n", "theirs": "t\n"})
	tree := browseTree(u, "", map[string]string{"a": "a\n", "ours": "o\n", "theirs": "t\n"})
	merge := u.Git("commit-tree", tree, "-p", ours, "-p", theirs, "-m", "merge side")
	u.SetRef("refs/heads/main", merge)
	e.sync(r, u)

	c, err := r.Commit(ctx, merge)
	if err != nil || !slices.Equal(c.Parents, []string{ours, theirs}) || c.Subject != "merge side" {
		t.Fatalf("merge commit = %+v, %v", c, err)
	}
	d, err := r.Diff(ctx, merge, 0, 0)
	if err != nil || d.Truncated {
		t.Fatal(err)
	}
	// Against the first parent: what the merge brought in, once.
	patch := string(d.Patch)
	if !strings.Contains(patch, "+++ b/theirs") || strings.Contains(patch, "b/ours") || strings.Count(patch, "diff --git") != 1 {
		t.Errorf("merge patch:\n%s", patch)
	}
}

func TestBrowseParseCommit(t *testing.T) {
	raw := "tree " + strings.Repeat("a", 40) + "\n" +
		"parent " + strings.Repeat("b", 40) + "\n" +
		"parent " + strings.Repeat("c", 40) + "\n" +
		"author A U Thor <a@example.com> 1700000000 +0100\n" +
		"committer  <> 1700000100 -0800\n" +
		"encoding ISO-8859-1\n" +
		"gpgsig -----BEGIN PGP SIGNATURE-----\n \n iQEz\n -----END PGP SIGNATURE-----\n" +
		"unknown header\n" +
		"\n\n  subject line one\nsubject line two\n\nbody one\n\nbody two\n\n"
	c := parseCommit([]byte(raw))
	if c.Tree != strings.Repeat("a", 40) || len(c.Parents) != 2 || c.AuthorName != "A U Thor" || c.AuthorEmail != "a@example.com" ||
		c.AuthorTime.Unix() != 1700000000 || c.CommitterName != "" || c.CommitterEmail != "" || c.CommitTime.Unix() != 1700000100 {
		t.Errorf("headers = %+v", c)
	}
	if c.Subject != "subject line one subject line two" || c.Body != "body one\n\nbody two" {
		t.Errorf("message = %q / %q", c.Subject, c.Body)
	}
	// Malformed objects never fail, they just yield less.
	for _, raw := range []string{"", "\n\n", "author", "author no email 12", "author a <b", "author >a< x y", "tree\nauthor a <b> notatime +0000\n\nonly subject"} {
		_ = parseCommit([]byte(raw))
	}
	if name, email, when := parseIdent("just a name"); name != "just a name" || email != "" || !when.IsZero() {
		t.Errorf("parseIdent without an email = %q, %q, %v", name, email, when)
	}
	if name, email, _ := parseIdent("a <b <c>> 5 +0000"); name != "a" || email != "b <c>" {
		t.Errorf("parseIdent with nested brackets = %q, %q", name, email)
	}
	if c := parseCommit([]byte("tree x\n\nonly subject")); c.Subject != "only subject" || c.Body != "" {
		t.Errorf("subject only = %+v", c)
	}
}

func TestBrowseRefs(t *testing.T) {
	f := newBrowseFixture(t)
	ctx := context.Background()
	// A commit dated long ago, so ordering by date is observable.
	tree := f.u.Git("rev-parse", f.root+"^{tree}")
	old := f.u.GitInput(fmt.Appendf(nil, "tree %s\nauthor a <a@b> 1000000000 +0000\ncommitter a <a@b> 1000000000 +0000\n\nancient <i>subject</i>\n\nbody\n", tree),
		"hash-object", "-t", "commit", "-w", "--stdin")
	f.u.SetRef("refs/heads/aaa-old", old)
	f.u.Tag("aaa-old-tag", old)
	f.u.Tag("tree-tag", tree)
	f.e.sync(f.r, f.u)

	branches, err := f.r.Branches(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, b := range branches {
		names = append(names, b.Name)
		if b.Ref != "refs/heads/"+b.Name || b.Commit != b.OID || b.Time.IsZero() {
			t.Errorf("branch %+v", b)
		}
	}
	// Newest first, then by name. The three recent commits were made at
	// the wall clock and may or may not share a second.
	ordered := slices.IsSortedFunc(branches, func(a, b RefInfo) int {
		if c := b.Time.Compare(a.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	if len(names) != 4 || names[3] != "aaa-old" || !ordered {
		t.Errorf("branches = %v; want newest first, then by name, with aaa-old last", names)
	}
	last := branches[3]
	if last.Time.Unix() != 1000000000 || last.Subject != "ancient <i>subject</i>" || last.OID != old {
		t.Errorf("old branch = %+v", last)
	}

	tags, err := f.r.Tags(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]RefInfo{}
	for _, tag := range tags {
		byName[tag.Name] = tag
	}
	if len(tags) != 5 || tags[3].Name != "aaa-old-tag" || tags[4].Name != "tree-tag" {
		t.Errorf("tags = %+v", tags)
	}
	v1 := byName["v1"]
	if v1.OID != f.u.Rev("refs/tags/v1") || v1.Commit != f.tip || v1.OID == v1.Commit || !strings.HasPrefix(v1.Subject, "release one") {
		t.Errorf("annotated tag = %+v", v1)
	}
	if nested := byName["feature/x/y"]; nested.Ref != "refs/tags/feature/x/y" || nested.Commit != f.root {
		t.Errorf("tag with slashes = %+v", nested)
	}
	if tt := byName["tree-tag"]; tt.OID != tree || tt.Commit != "" {
		t.Errorf("tag of a tree = %+v", tt)
	}
	// A tag of a tree is not a revision that can be browsed.
	if _, _, err := f.r.ResolveRev(ctx, "tree-tag"); !errors.Is(err, ErrNotFound) {
		t.Errorf("ResolveRev(tree-tag) = %v", err)
	}
}

func TestBrowseSnapshotsPage(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u := e.up.Create("r")
	r := e.repo(1)
	if snaps, err := r.SnapshotsPage(ctx, 0, 10); err != nil || len(snaps) != 0 {
		t.Fatalf("SnapshotsPage without a log = %v, %v", snaps, err)
	}
	for i := range 5 {
		u.Commit("main", fmt.Sprintf("c%d", i))
		e.sync(r, u)
	}
	all, err := r.Snapshots(ctx, 0)
	if err != nil || len(all) != 5 {
		t.Fatalf("Snapshots = %d, %v", len(all), err)
	}
	commits := func(snaps []Snapshot) []string {
		out := make([]string, len(snaps))
		for i, s := range snaps {
			out[i] = s.Commit
		}
		return out
	}
	for _, tt := range []struct{ skip, limit, from, to int }{
		{0, 2, 0, 2}, {2, 2, 2, 4}, {4, 2, 4, 5}, {5, 2, 5, 5}, {-3, 0, 0, 1}, {0, 1 << 30, 0, 5}, {1 << 40, 5, 5, 5},
	} {
		page, err := r.SnapshotsPage(ctx, tt.skip, tt.limit)
		if err != nil || !slices.Equal(commits(page), commits(all[tt.from:tt.to])) {
			t.Errorf("SnapshotsPage(%d, %d) = %v, %v; want entries %d..%d", tt.skip, tt.limit, commits(page), err, tt.from, tt.to)
		}
	}
	page, err := r.SnapshotsPage(ctx, 1, 1)
	if err != nil || len(page) != 1 || len(page[0].Changes) != 1 || page[0].Changes[0].Kind != KindUpdate || page[0].Expired {
		t.Errorf("page entry = %+v, %v", page, err)
	}
}
