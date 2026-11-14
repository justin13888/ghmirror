package mirror

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBrowseSplitRev(t *testing.T) {
	refs := map[string]string{
		"refs/heads/main":        "1",
		"refs/heads/feature/x":   "2",
		"refs/tags/feature/x/y":  "3",
		"refs/heads/dup":         "4",
		"refs/tags/dup":          "5",
		"refs/tags/v1.0":         "6",
		"refs/ghmirror/log":      "7",
		"refs/heads/refs/heads/": "8", // never produced by git; must not confuse
	}
	for _, tt := range []struct {
		spec, ref, name, rest string
		ok                    bool
	}{
		{"main", "refs/heads/main", "main", "", true},
		{"main/", "refs/heads/main", "main", "", true},
		{"main/src/a.go", "refs/heads/main", "main", "src/a.go", true},
		{"feature/x", "refs/heads/feature/x", "feature/x", "", true},
		{"feature/x/z", "refs/heads/feature/x", "feature/x", "z", true},
		{"feature/x/y", "refs/tags/feature/x/y", "feature/x/y", "", true},
		{"feature/x/y/z", "refs/tags/feature/x/y", "feature/x/y", "z", true},
		{"dup/f", "refs/heads/dup", "dup", "f", true},
		{"v1.0/a/b", "refs/tags/v1.0", "v1.0", "a/b", true},
		{"feature", "", "", "", false},
		{"mainx", "", "", "", false},
		{"", "", "", "", false},
		{"/main", "", "", "", false},
		{"ghmirror/log", "", "", "", false},
		{"refs/heads/main", "", "", "", false},
		{"heads/main", "", "", "", false},
	} {
		ref, name, rest, ok := SplitRev(refs, tt.spec)
		if ref != tt.ref || name != tt.name || rest != tt.rest || ok != tt.ok {
			t.Errorf("SplitRev(%q) = %q, %q, %q, %v; want %q, %q, %q, %v",
				tt.spec, ref, name, rest, ok, tt.ref, tt.name, tt.rest, tt.ok)
		}
	}
}

func TestBrowseValidPath(t *testing.T) {
	for _, p := range []string{"", "a", "a/b", "-dash", "a/-b", "sp ace", "new\nline", "..a", "a..", "...", ":(glob)x", "*"} {
		if !ValidPath(p) {
			t.Errorf("ValidPath(%q) = false", p)
		}
	}
	for _, p := range []string{
		"/", "/a", "a/", "a//b", ".", "..", "a/..", "../a", "a/../b", "a/./b", "./a", "a\x00b",
		strings.Repeat("a", maxPathLen+1),
	} {
		if ValidPath(p) {
			t.Errorf("ValidPath(%q) = true", p)
		}
	}
}

func TestBrowseResolveRev(t *testing.T) {
	f := newBrowseFixture(t)
	ctx := context.Background()
	annotated := f.u.Rev("refs/tags/v1")
	for _, tt := range []struct {
		spec string
		want Rev
		rest string
	}{
		{"", Rev{"main", "refs/heads/main", f.tip}, ""},
		{"main", Rev{"main", "refs/heads/main", f.tip}, ""},
		{"main/src/main.go", Rev{"main", "refs/heads/main", f.tip}, "src/main.go"},
		{"main/-dash", Rev{"main", "refs/heads/main", f.tip}, "-dash"},
		{"feature/x/y/z", Rev{"feature/x/y", "refs/tags/feature/x/y", f.root}, "z"},
		{"feature/x/f", Rev{"feature/x", "refs/heads/feature/x", f.feat}, "f"},
		{"dup", Rev{"dup", "refs/heads/dup", f.tip}, ""},
		{"v1/README.md", Rev{"v1", "refs/tags/v1", f.tip}, "README.md"},
		{f.root, Rev{f.root, "", f.root}, ""},
		{f.root + "/src/y/z", Rev{f.root, "", f.root}, "src/y/z"},
		{annotated + "/src", Rev{annotated, "", f.tip}, "src"}, // a tag object peels
	} {
		rev, rest, err := f.r.ResolveRev(ctx, tt.spec)
		if err != nil || rev != tt.want || rest != tt.rest {
			t.Errorf("ResolveRev(%q) = %+v, %q, %v; want %+v, %q", tt.spec, rev, rest, err, tt.want, tt.rest)
		}
	}

	blob := f.e.mustRun(f.r, "rev-parse", f.tip+":README.md")
	notFound := []string{
		"nope", "feature", "main@{1}", "main~1", "main^", "main^{tree}", "HEAD", "HEAD~1", "@", "main..dup",
		":/root", "-n", "--all", "--output=/tmp/x", "refs/heads/main", "heads/main", "ghmirror/log",
		strings.Repeat("0", 40), strings.Repeat("0", 40) + "/a", blob, strings.ToUpper(f.tip), f.tip[:12],
		f.tip + "~1", "/main",
	}
	for _, spec := range notFound {
		if _, _, err := f.r.ResolveRev(ctx, spec); !errors.Is(err, ErrNotFound) {
			t.Errorf("ResolveRev(%q) = %v, want ErrNotFound", spec, err)
		}
	}
	invalid := []string{
		"main/../x", "main/a/../../x", "main//a", "main/./a", "main/a/", f.tip + "/..", f.tip + "//a",
		"main/a\x00b", "main/" + strings.Repeat("a", 3*maxPathLen),
	}
	for _, spec := range invalid {
		if _, _, err := f.r.ResolveRev(ctx, spec); !errors.Is(err, ErrInvalid) {
			t.Errorf("ResolveRev(%q) = %v, want ErrInvalid", spec, err)
		}
	}
}

// A commit upstream force-pushed away is still resolvable by SHA, and the
// default branch falls back when HEAD names a branch that does not exist.
func TestBrowseResolveArchivedAndDefault(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	u := e.up.Create("r")
	r := e.repo(1)

	if _, _, err := r.ResolveRev(ctx, ""); !errors.Is(err, ErrEmptyRepo) {
		t.Fatalf("ResolveRev on an empty repository = %v, want ErrEmptyRepo", err)
	}
	if _, err := r.DefaultRev(ctx); !errors.Is(err, ErrEmptyRepo) {
		t.Fatalf("DefaultRev on an empty repository = %v", err)
	}
	if _, _, err := r.ResolveRev(ctx, "main"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ResolveRev(main) on an empty repository = %v", err)
	}
	for _, list := range []func(context.Context) ([]RefInfo, error){r.Branches, r.Tags} {
		if infos, err := list(ctx); err != nil || len(infos) != 0 {
			t.Fatalf("ref listing of an empty repository = %v, %v", infos, err)
		}
	}

	old := u.Commit("zeta", "one")
	u.Commit("alpha", "other")
	u.Tag("only-a-tag", old)
	u.SetHead("gone")
	e.sync(r, u)
	rev, err := r.DefaultRev(ctx)
	if err != nil || rev.Name != "alpha" || rev.Ref != "refs/heads/alpha" {
		t.Fatalf("DefaultRev with a dangling HEAD = %+v, %v; want alpha", rev, err)
	}
	u.SetHead("zeta")
	e.sync(r, u)
	if rev, err = r.DefaultRev(ctx); err != nil || rev.Name != "zeta" || rev.OID != old {
		t.Fatalf("DefaultRev = %+v, %v; want zeta", rev, err)
	}

	forced := u.ForcePush("zeta", "rewritten")
	e.sync(r, u)
	rev, _, err = r.ResolveRev(ctx, old)
	if err != nil || rev.OID != old || rev.Ref != "" {
		t.Fatalf("ResolveRev(archived SHA) = %+v, %v", rev, err)
	}
	if rev, _, err = r.ResolveRev(ctx, "zeta"); err != nil || rev.OID != forced {
		t.Fatalf("ResolveRev(zeta) = %+v, %v; want %s", rev, err, forced)
	}
	for oid, want := range map[string]bool{old: true, forced: true, strings.Repeat("1", 40): false} {
		if got, err := r.Exists(ctx, oid); err != nil || got != want {
			t.Errorf("Exists(%s) = %v, %v; want %v", oid, got, err, want)
		}
	}
	if _, err := r.Exists(ctx, "main"); !errors.Is(err, ErrInvalid) {
		t.Errorf("Exists(main) = %v, want ErrInvalid", err)
	}

	// Only tags: nothing to default to.
	u.DeleteRef("refs/heads/zeta")
	u.DeleteRef("refs/heads/alpha")
	e.sync(r, u)
	if _, err := r.DefaultRev(ctx); !errors.Is(err, ErrEmptyRepo) {
		t.Fatalf("DefaultRev with tags only = %v, want ErrEmptyRepo", err)
	}
}

func FuzzSplitRev(f *testing.F) {
	for _, s := range []string{"", "main", "main/a/b", "feature/x/y/z", "/", "//", "a//b", "dup/", "\x00", "main/../x"} {
		f.Add(s, "main", "feature/x")
	}
	f.Fuzz(func(t *testing.T, spec, a, b string) {
		refs := map[string]string{
			"refs/heads/" + a: "1", "refs/tags/" + b: "2", "refs/tags/" + a: "3", "refs/heads/dup": "4",
		}
		ref, name, rest, ok := SplitRev(refs, spec)
		if !ok {
			if ref != "" || name != "" || rest != "" {
				t.Fatalf("SplitRev(%q) not ok but returned %q, %q, %q", spec, ref, name, rest)
			}
			return
		}
		if _, found := refs[ref]; !found {
			t.Fatalf("SplitRev(%q) returned ref %q, which is not a live ref", spec, ref)
		}
		if name == "" || (ref != "refs/heads/"+name && ref != "refs/tags/"+name) {
			t.Fatalf("SplitRev(%q): ref %q does not belong to name %q", spec, ref, name)
		}
		if _, isHead := refs["refs/heads/"+name]; isHead && ref != "refs/heads/"+name {
			t.Fatalf("SplitRev(%q) preferred the tag over branch %q", spec, name)
		}
		if spec != name && spec != name+"/"+rest {
			t.Fatalf("SplitRev(%q) = %q + %q does not reconstruct the input", spec, name, rest)
		}
	})
}

func FuzzValidPath(f *testing.F) {
	for _, s := range []string{"", "a", "a/b", "../a", "a/..", "a//b", "/a", "a/", ".", "a\x00", "-x", "a/./b"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, p string) {
		if !ValidPath(p) || p == "" {
			return
		}
		if len(p) > maxPathLen || strings.ContainsRune(p, 0) || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
			t.Fatalf("ValidPath accepted %q", p)
		}
		for seg := range strings.SplitSeq(p, "/") {
			if seg == "" || seg == "." || seg == ".." {
				t.Fatalf("ValidPath accepted %q with segment %q", p, seg)
			}
		}
	})
}
