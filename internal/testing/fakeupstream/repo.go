package fakeupstream

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// Repo is one bare upstream repository. Its helpers fail the test on error.
type Repo struct {
	s    *Server
	name string
	path string
}

// Create makes an empty bare repository served at <URL>/<name>.git, with
// HEAD pointing at the unborn branch main.
func (s *Server) Create(name string) *Repo {
	s.tb.Helper()
	r := &Repo{s: s, name: name, path: filepath.Join(s.root, name+".git")}
	s.run("", nil, "init", "--quiet", "--bare", "--initial-branch=main", "--template=", r.path)
	r.Git("config", "uploadpack.allowAnySHA1InWant", "true")
	return r
}

func (s *Server) run(dir string, stdin []byte, args ...string) string {
	s.tb.Helper()
	cmd := gitx.Cmd{Dir: dir, Args: args}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	res, err := s.git.Run(context.Background(), cmd)
	if err != nil {
		s.tb.Fatalf("fakeupstream: %v", err)
	}
	return strings.TrimSpace(string(res.Stdout))
}

// Rename moves the repository to <URL>/<name>.git, as a rename or transfer
// on GitHub does; the old URL stops working.
func (r *Repo) Rename(name string) {
	r.s.tb.Helper()
	path := filepath.Join(r.s.root, name+".git")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		r.s.tb.Fatalf("fakeupstream: %v", err)
	}
	if err := os.Rename(r.path, path); err != nil {
		r.s.tb.Fatalf("fakeupstream: %v", err)
	}
	r.name, r.path = name, path
}

// Name is the path of the repository below the server URL, without ".git".
func (r *Repo) Name() string { return r.name }

// URL is the clone URL, without credentials.
func (r *Repo) URL() string { return r.s.URL + "/" + r.name + ".git" }

// Path is the repository directory on disk.
func (r *Repo) Path() string { return r.path }

// Git runs a git command in the repository and returns trimmed stdout.
func (r *Repo) Git(args ...string) string {
	r.s.tb.Helper()
	return r.s.run(r.path, nil, args...)
}

// GitInput is Git with data on stdin.
func (r *Repo) GitInput(stdin []byte, args ...string) string {
	r.s.tb.Helper()
	return r.s.run(r.path, stdin, args...)
}

// Rev resolves a ref or revision to a full object ID; "" when it is missing.
func (r *Repo) Rev(rev string) string {
	res, err := r.s.git.Run(context.Background(), gitx.Cmd{
		Dir:  r.path,
		Args: []string{"rev-parse", "--verify", "--quiet", "--end-of-options", rev},
	})
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(res.Stdout))
}

// Refs returns every ref under refs/heads and refs/tags with its object ID.
func (r *Repo) Refs() map[string]string {
	r.s.tb.Helper()
	out := r.Git("for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/tags")
	refs := map[string]string{}
	for line := range strings.SplitSeq(out, "\n") {
		if sha, name, ok := strings.Cut(line, " "); ok {
			refs[name] = sha
		}
	}
	return refs
}

func (r *Repo) next() int {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.s.counter++
	return r.s.counter
}

// commitObject writes a commit whose tree holds one file with the content.
func (r *Repo) commitObject(content []byte, msg string, parents ...string) string {
	r.s.tb.Helper()
	n := r.next()
	blob := r.GitInput(content, "hash-object", "-w", "--stdin")
	tree := r.GitInput(fmt.Appendf(nil, "100644 blob %s\tfile-%d.txt\n", blob, n), "mktree")
	args := []string{"commit-tree", tree, "-m", fmt.Sprintf("%s (#%d)", msg, n)}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return r.Git(args...)
}

// Commit adds a new commit to the branch, creating the branch if needed, and
// returns its object ID. A fast-forward from upstream's point of view.
func (r *Repo) Commit(branch, msg string) string {
	r.s.tb.Helper()
	return r.CommitContent(branch, msg, fmt.Appendf(nil, "%s %d\n", msg, r.next()))
}

// CommitContent is Commit with explicit file content.
func (r *Repo) CommitContent(branch, msg string, content []byte) string {
	r.s.tb.Helper()
	ref := "refs/heads/" + branch
	var parents []string
	if tip := r.Rev(ref); tip != "" {
		parents = append(parents, tip)
	}
	sha := r.commitObject(content, msg, parents...)
	r.Git("update-ref", ref, sha)
	return sha
}

// ForcePush replaces the branch tip with a new commit that does not descend
// from the old tip, and returns the new object ID.
func (r *Repo) ForcePush(branch, msg string) string {
	r.s.tb.Helper()
	sha := r.commitObject(fmt.Appendf(nil, "%s %d\n", msg, r.next()), msg)
	r.Git("update-ref", "refs/heads/"+branch, sha)
	return sha
}

// SetRef points a full ref name at an object, creating or moving it.
func (r *Repo) SetRef(ref, sha string) {
	r.s.tb.Helper()
	r.Git("update-ref", ref, sha)
}

// DeleteRef removes a full ref name.
func (r *Repo) DeleteRef(ref string) {
	r.s.tb.Helper()
	r.Git("update-ref", "-d", ref)
}

// Tag creates or moves a lightweight tag.
func (r *Repo) Tag(name, sha string) {
	r.s.tb.Helper()
	r.SetRef("refs/tags/"+name, sha)
}

// AnnotatedTag creates or moves an annotated tag and returns the object ID
// of the tag object.
func (r *Repo) AnnotatedTag(name, sha, msg string) string {
	r.s.tb.Helper()
	r.Git("tag", "--force", "-a", "-m", fmt.Sprintf("%s (#%d)", msg, r.next()), name, sha)
	return r.Rev("refs/tags/" + name)
}

// SetHead changes the default branch.
func (r *Repo) SetHead(branch string) {
	r.s.tb.Helper()
	r.Git("symbolic-ref", "HEAD", "refs/heads/"+branch)
}
