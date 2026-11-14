package mirror

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// Hostile file names the browse fixture carries.
const (
	scriptName  = "<script>alert(1);<b>.txt" // no "/": git names cannot hold one
	newlineName = "new\nline.txt"
	quoteName   = "sp ace 'q\" ü.txt"
)

// browseTree writes the tree of everything under dir and returns its ID. A
// name ending in "@" becomes a symlink to its content.
func browseTree(u *fakeupstream.Repo, dir string, files map[string]string) string {
	type entry struct{ mode, typ, oid, name string }
	entries := map[string]entry{}
	for name, content := range files {
		rel := name
		if dir != "" {
			var ok bool
			if rel, ok = strings.CutPrefix(name, dir+"/"); !ok {
				continue
			}
		}
		first, _, nested := strings.Cut(rel, "/")
		if _, done := entries[first]; done {
			continue
		}
		if nested {
			entries[first] = entry{"040000", "tree", browseTree(u, path.Join(dir, first), files), first}
			continue
		}
		oid := u.GitInput([]byte(content), "hash-object", "-w", "--stdin")
		if link, ok := strings.CutSuffix(first, "@"); ok {
			entries[first] = entry{"120000", "blob", oid, link}
			continue
		}
		entries[first] = entry{"100644", "blob", oid, first}
	}
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var in strings.Builder
	for _, k := range keys {
		e := entries[k]
		fmt.Fprintf(&in, "%s %s %s\t%s\x00", e.mode, e.typ, e.oid, e.name)
	}
	return u.GitInput([]byte(in.String()), "mktree", "-z")
}

// commitFiles adds a commit whose tree is exactly files to the branch.
func commitFiles(u *fakeupstream.Repo, branch, msg string, files map[string]string) string {
	args := []string{"commit-tree", browseTree(u, "", files), "-m", msg}
	ref := "refs/heads/" + branch
	if tip := u.Rev(ref); tip != "" {
		args = append(args, "-p", tip)
	}
	sha := u.Git(args...)
	u.SetRef(ref, sha)
	return sha
}

// bigText is n numbered lines.
func bigText(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "line %06d of a large file\n", i)
	}
	return b.String()
}

// browseFiles is the tree of the fixture's main branch.
func browseFiles() map[string]string {
	return map[string]string{
		"README.md":       "# hello\n",
		"readme.txt":      "plain\n",
		"src/main.go":     "package main\n",
		"src/y/z":         "nested\n",
		"src/README":      "src readme\n",
		"src/readme.rst":  "rst\n",
		scriptName:        "x\n",
		newlineName:       "newline\n",
		quoteName:         "quoted\n",
		"-dash":           "dash\n",
		"*":               "star\n",
		":(glob)x":        "magic\n",
		"bin.dat":         "ab\x00cd",
		"empty":           "",
		"big.txt":         bigText(5000),
		"link@":           "README.md",
		"docs/README.md@": "../README.md",
	}
}

// browseFixture is a mirror of a repository with:
//
//	main            two commits (root, then one changing big.txt)
//	feature/x       branch with y/z
//	feature/x/y     tag (of main's root) sharing a prefix with the branch
//	dup             a branch and a tag of that name on different commits
//	v1              annotated tag of main's tip
type browseFixture struct {
	e    *env
	r    *Repo
	u    *fakeupstream.Repo
	root string // main's first commit
	tip  string // main's second commit
	feat string // feature/x
}

func newBrowseFixture(t *testing.T) *browseFixture {
	t.Helper()
	e := newEnv(t)
	u := e.up.Create("browse")
	f := &browseFixture{e: e, u: u, r: e.repo(1)}
	files := browseFiles()
	f.root = commitFiles(u, "main", "root commit\n\nFirst body line.\n\nSecond paragraph.", files)
	files["big.txt"] = strings.Replace(files["big.txt"], "line 000001 ", "LINE 000001 ", 1)
	files["src/new.go"] = "package main // new\n"
	f.tip = commitFiles(u, "main", "second <b>commit</b>", files)
	f.feat = commitFiles(u, "feature/x", "feature", map[string]string{"y/z": "on the branch\n", "f": "f\n"})
	u.Tag("feature/x/y", f.root)
	u.SetRef("refs/heads/dup", f.tip)
	u.Tag("dup", f.root)
	u.AnnotatedTag("v1", f.tip, "release one")
	e.sync(f.r, u)
	return f
}
