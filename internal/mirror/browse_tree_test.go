package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestBrowseTree(t *testing.T) {
	f := newBrowseFixture(t)
	ctx := context.Background()

	root, err := f.r.Tree(ctx, f.tip, "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	byName := map[string]Entry{}
	for _, e := range root {
		names = append(names, e.Name)
		byName[e.Name] = e
	}
	want := []string{"docs", "src"} // directories first
	files := []string{"*", "-dash", ":(glob)x", scriptName, "README.md", "big.txt", "bin.dat", "empty", "link", newlineName, "readme.txt", quoteName}
	slices.Sort(files)
	want = append(want, files...)
	if !slices.Equal(names, want) {
		t.Fatalf("root entries:\n got %q\nwant %q", names, want)
	}
	if e := byName["src"]; e.Type != "tree" || e.Mode != "040000" || e.Size != -1 {
		t.Errorf("src = %+v", e)
	}
	if e := byName["link"]; e.Type != "blob" || e.Mode != "120000" || e.Size != int64(len("README.md")) {
		t.Errorf("symlink = %+v", e)
	}
	if e := byName["bin.dat"]; e.Mode != "100644" || e.Size != 5 || !validSHA(e.OID) {
		t.Errorf("bin.dat = %+v", e)
	}

	sub, err := f.r.Tree(ctx, f.tip, "src/y")
	if err != nil || len(sub) != 1 || sub[0].Name != "z" {
		t.Fatalf("Tree(src/y) = %+v, %v", sub, err)
	}
	// Not directories, absent, or on another commit.
	for _, p := range []string{"README.md", "src/main.go", "nope", "src/nope", "README.md/x", "link", "src/new.go/"} {
		if _, err := f.r.Tree(ctx, f.tip, p); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrInvalid) {
			t.Errorf("Tree(%q) = %v, want not found", p, err)
		}
	}
	if _, err := f.r.Tree(ctx, f.root, "src/new.go"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a file added later exists at the root commit: %v", err)
	}
	for _, p := range []string{"..", "../x", "src/..", "src/../..", "/src", "src//y", "./src", "a\x00"} {
		if _, err := f.r.Tree(ctx, f.tip, p); !errors.Is(err, ErrInvalid) {
			t.Errorf("Tree(%q) = %v, want ErrInvalid", p, err)
		}
		if _, err := f.r.Stat(ctx, f.tip, p); !errors.Is(err, ErrInvalid) {
			t.Errorf("Stat(%q) = %v, want ErrInvalid", p, err)
		}
	}
	// The commit is only ever a 40-hex object ID.
	for _, c := range []string{"main", "HEAD", "--all", "", f.tip[:10], f.tip + "^"} {
		if _, err := f.r.Tree(ctx, c, ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("Tree(commit %q) = %v, want ErrInvalid", c, err)
		}
	}
	missing := strings.Repeat("0", 40)
	if _, err := f.r.Tree(ctx, missing, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("Tree(missing commit) = %v", err)
	}
	if _, err := f.r.Stat(ctx, missing, "a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Stat(missing commit, a) = %v", err)
	}
}

// Names are looked up literally: no glob, no pathspec magic, no option.
func TestBrowseStatHostileNames(t *testing.T) {
	f := newBrowseFixture(t)
	ctx := context.Background()
	for _, name := range []string{scriptName, newlineName, quoteName, "-dash", "*", ":(glob)x", "src/y/z", "src"} {
		e, err := f.r.Stat(ctx, f.tip, name)
		if err != nil {
			t.Errorf("Stat(%q): %v", name, err)
			continue
		}
		if want := name[strings.LastIndexByte(name, '/')+1:]; e.Name != want {
			t.Errorf("Stat(%q).Name = %q, want %q", name, e.Name, want)
		}
	}
	// Patterns that would match something if git expanded them.
	for _, name := range []string{"READ*", "*.md", ":(glob)**", ":(icase)readme.md", ":/README.md", "sr?", "[s]rc", "--long", "-z"} {
		if e, err := f.r.Stat(ctx, f.tip, name); !errors.Is(err, ErrNotFound) {
			t.Errorf("Stat(%q) = %+v, %v; want ErrNotFound", name, e, err)
		}
	}
	e, err := f.r.Stat(ctx, f.tip, "")
	if err != nil || e.Type != "tree" || e.Name != "" || e.OID != f.e.mustRun(f.r, "rev-parse", f.tip+"^{tree}") {
		t.Errorf("Stat(root) = %+v, %v", e, err)
	}
}

func TestBrowseSubmoduleAndTreeCap(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u := e.up.Create("r")
	r := e.repo(1)
	base := u.Commit("main", "base")
	blob := u.GitInput([]byte("x"), "hash-object", "-w", "--stdin")
	var in strings.Builder
	fmt.Fprintf(&in, "160000 commit %s\tsub\x00", base)
	for i := range MaxTreeEntries + 1 {
		fmt.Fprintf(&in, "100644 blob %s\tf%05d\x00", blob, i)
	}
	wide := u.GitInput([]byte(in.String()), "mktree", "-z", "--missing")
	tree := u.GitInput(fmt.Appendf(nil, "040000 tree %s\twide\x00160000 commit %s\tmod\x00", wide, base), "mktree", "-z", "--missing")
	tip := u.Git("commit-tree", tree, "-p", base, "-m", "wide")
	u.SetRef("refs/heads/main", tip)
	e.sync(r, u)

	entries, err := r.Tree(ctx, tip, "")
	if err != nil || len(entries) != 2 {
		t.Fatalf("Tree = %+v, %v", entries, err)
	}
	if entries[0].Name != "wide" || entries[1] != (Entry{Name: "mod", Mode: "160000", Type: "commit", OID: base, Size: -1}) {
		t.Fatalf("entries = %+v", entries)
	}
	if _, err := r.Tree(ctx, tip, "wide"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Tree of %d entries = %v, want ErrTooLarge", MaxTreeEntries+2, err)
	}
	// A submodule is neither a directory nor a file here.
	if _, err := r.Tree(ctx, tip, "mod"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Tree(submodule) = %v", err)
	}
	if _, err := r.Blob(ctx, tip, "mod", 1<<20); !errors.Is(err, ErrNotFound) {
		t.Errorf("Blob(submodule) = %v", err)
	}
	if _, ok, err := r.Readme(ctx, tip, ""); err != nil || ok {
		t.Errorf("Readme without a README = %v, %v", ok, err)
	}
}

func TestBrowseReadme(t *testing.T) {
	f := newBrowseFixture(t)
	ctx := context.Background()
	for dir, want := range map[string]string{"": "README.md", "src": "README", "src/y": "", "docs": ""} {
		e, ok, err := f.r.Readme(ctx, f.tip, dir)
		if err != nil || ok != (want != "") || e.Name != want {
			t.Errorf("Readme(%q) = %+v, %v, %v; want %q", dir, e, ok, err, want)
		}
	}
	if _, _, err := f.r.Readme(ctx, f.tip, "README.md"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Readme of a file = %v", err)
	}
}

func TestBrowseBlob(t *testing.T) {
	f := newBrowseFixture(t)
	ctx := context.Background()
	const limit = 64 << 10

	for name, want := range map[string]string{
		"README.md": "# hello\n", scriptName: "x\n", newlineName: "newline\n", quoteName: "quoted\n",
		"-dash": "dash\n", "src/y/z": "nested\n", "empty": "", "link": "README.md",
	} {
		b, err := f.r.Blob(ctx, f.tip, name, limit)
		if err != nil || string(b.Data) != want || b.Data == nil || b.Size != int64(len(want)) || b.TooLarge || b.Binary {
			t.Errorf("Blob(%q) = %+v, %v", name, b, err)
		}
	}
	bin, err := f.r.Blob(ctx, f.tip, "bin.dat", limit)
	if err != nil || !bin.Binary || !bytes.Equal(bin.Data, []byte("ab\x00cd")) {
		t.Errorf("binary blob = %+v, %v", bin, err)
	}
	big, err := f.r.Blob(ctx, f.tip, "big.txt", limit)
	if err != nil || !big.TooLarge || big.Data != nil || big.Size <= limit || !validSHA(big.OID) {
		t.Errorf("big blob = TooLarge %v, %d data bytes, size %d, %v", big.TooLarge, len(big.Data), big.Size, err)
	}
	// Exactly at the cap is still read.
	if b, err := f.r.Blob(ctx, f.tip, "big.txt", big.Size); err != nil || b.TooLarge || int64(len(b.Data)) != big.Size {
		t.Errorf("blob at the cap: TooLarge %v, %d bytes, %v", b.TooLarge, len(b.Data), err)
	}
	for _, p := range []string{"", "src", "nope", "src/nope", "README.md/x"} {
		if _, err := f.r.Blob(ctx, f.tip, p, limit); !errors.Is(err, ErrNotFound) {
			t.Errorf("Blob(%q) = %v, want ErrNotFound", p, err)
		}
	}
	if _, err := f.r.Blob(ctx, f.tip, "../README.md", limit); !errors.Is(err, ErrInvalid) {
		t.Errorf("Blob(traversal) = %v", err)
	}

	var out bytes.Buffer
	if err := f.r.StreamBlob(ctx, &out, big.OID); err != nil || int64(out.Len()) != big.Size {
		t.Fatalf("StreamBlob wrote %d of %d bytes: %v", out.Len(), big.Size, err)
	}
	if !strings.HasPrefix(out.String(), "line 000000") || !strings.Contains(out.String(), "LINE 000001") {
		t.Error("StreamBlob content is not the file")
	}
	out.Reset()
	for oid, want := range map[string]error{
		f.tip: ErrNotFound, strings.Repeat("0", 40): ErrNotFound, "main": ErrInvalid, "-p": ErrInvalid, "": ErrInvalid,
	} {
		if err := f.r.StreamBlob(ctx, &out, oid); !errors.Is(err, want) || out.Len() != 0 {
			t.Errorf("StreamBlob(%q) = %v (%d bytes), want %v", oid, err, out.Len(), want)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := f.r.StreamBlob(cancelled, &out, big.OID); err == nil {
		t.Error("StreamBlob with a cancelled context succeeded")
	}
}

func TestBrowseIsBinary(t *testing.T) {
	long := append(bytes.Repeat([]byte("a"), binarySniffLen), 0)
	for _, tt := range []struct {
		data []byte
		want bool
	}{
		{nil, false}, {[]byte("text\n"), false}, {[]byte{0}, true}, {[]byte("a\x00b"), true},
		{long, false}, // a NUL past the window is not looked at
		{long[1:], true},
		{[]byte("\xff\xfe\xfd"), false},
	} {
		if got := IsBinary(tt.data); got != tt.want {
			t.Errorf("IsBinary(%d bytes) = %v, want %v", len(tt.data), got, tt.want)
		}
	}
}

func TestBrowseParseTreeEntry(t *testing.T) {
	for _, rec := range []string{"", "100644 blob abc 5", "100644 blob abc\tname", "100644 blob abc x\tname", "100644 blob abc 5\t"} {
		if _, _, err := parseTreeEntry(rec); err == nil {
			t.Errorf("parseTreeEntry(%q) accepted", rec)
		}
	}
	e, name, err := parseTreeEntry("100644 blob abc      12\tdir/na\tme")
	if err != nil || name != "dir/na\tme" || e.Name != "na\tme" || e.Size != 12 {
		t.Errorf("parseTreeEntry = %+v, %q, %v", e, name, err)
	}
}
