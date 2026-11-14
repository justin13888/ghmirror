package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// Errors of the browse queries. Callers map ErrNotFound and ErrInvalid to
// "not found": neither says anything about the repository.
var (
	// ErrNotFound: the revision, path or object does not exist.
	ErrNotFound = errors.New("mirror: no such revision, path or object")
	// ErrEmptyRepo: there is no branch to show.
	ErrEmptyRepo = errors.New("mirror: repository has no commits")
	// ErrTooLarge: git produced more than the query's cap allows.
	ErrTooLarge = errors.New("mirror: output exceeds the size cap")
	// ErrInvalid: the revision or path could never name anything.
	ErrInvalid = errors.New("mirror: invalid revision or path")
)

// Caps of the browse queries. Every reader runs git with a timeout and a
// bound on its output; none takes the repository mutex.
const (
	// browseTimeout bounds the plumbing commands behind one page.
	browseTimeout = 30 * time.Second
	// streamTimeout bounds sending one whole blob to a client. It is long
	// on purpose: what ends a download that is not making progress is the
	// writer's stall deadline, not a budget a large file on a slow link
	// would run out of.
	streamTimeout = 6 * time.Hour
	// maxBrowseOutput caps listings (refs, trees, logs) held in memory.
	maxBrowseOutput = 16 << 20
	// maxPathLen is the longest path or revision spec accepted.
	maxPathLen = 4096
)

// literalPathspecs makes git take path arguments as plain names: no globs
// and no ":(magic)".
var literalPathspecs = []string{"GIT_LITERAL_PATHSPECS=1"}

// Rev is a resolved revision.
type Rev struct {
	// Name is the revision as it appears in URLs: a branch or tag short
	// name ("main", "feature/x/y") or a 40-hex SHA.
	Name string
	// Ref is the full ref name; "" for a SHA.
	Ref string
	// OID is the commit the revision peels to.
	OID string
}

// validSHA accepts a lower-case 40-hex object ID, the only form in which a
// request may name an object directly.
func validSHA(s string) bool { return len(s) == 40 && validOID(s) }

// ValidPath reports whether p may name something inside a tree: "" is the
// root; otherwise slash-separated segments, none empty, "." or "..", no NUL,
// at most 4096 bytes. A leading "-" is allowed: a path only reaches git
// after the tree it is looked up in, never where an option could stand.
func ValidPath(p string) bool {
	if p == "" {
		return true
	}
	if len(p) > maxPathLen || strings.IndexByte(p, 0) >= 0 {
		return false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// SplitRev splits a URL remainder such as "feature/x/y/dir/file.go" into
// a revision and a path, given the full names of the live refs: the
// revision is the longest whole-segment prefix that is the short name of a
// branch or tag, a branch winning over a tag of the same name. It is pure
// and never treats spec as a git revision expression: a prefix either is a
// key of refs or is not.
func SplitRev(refs map[string]string, spec string) (ref, name, rest string, ok bool) {
	for end := len(spec); end > 0; end = strings.LastIndexByte(spec[:end], '/') {
		name = spec[:end]
		rest = ""
		if end < len(spec) {
			rest = spec[end+1:]
		}
		for _, prefix := range []string{headsPrefix, tagsPrefix} {
			if _, found := refs[prefix+name]; found {
				return prefix + name, name, rest, true
			}
		}
	}
	return "", "", "", false
}

// ResolveRev resolves the revision at the start of a URL remainder and
// returns it with the rest of the remainder, a path inside its tree.
//
// An empty spec is the default branch. A first segment of 40 lower-case hex
// digits names that object, peeled to a commit: any retained commit, live
// or archived. Anything else is matched against the live branches and tags
// with SplitRev. Nothing the caller passes is ever parsed by git as a
// revision expression.
func (r *Repo) ResolveRev(ctx context.Context, spec string) (Rev, string, error) {
	if spec == "" {
		rev, err := r.DefaultRev(ctx)
		return rev, "", err
	}
	if len(spec) > maxPathLen+maxPathLen || strings.IndexByte(spec, 0) >= 0 {
		return Rev{}, "", ErrInvalid
	}
	if first, rest, _ := strings.Cut(spec, "/"); validSHA(first) {
		if !ValidPath(rest) {
			return Rev{}, "", ErrInvalid
		}
		oid, err := r.peelCommit(ctx, first)
		if err != nil {
			return Rev{}, "", err
		}
		return Rev{Name: first, OID: oid}, rest, nil
	}
	refs, err := r.liveRefs(ctx)
	if err != nil {
		return Rev{}, "", err
	}
	ref, name, rest, ok := SplitRev(refs, spec)
	if !ok {
		return Rev{}, "", ErrNotFound
	}
	if !ValidPath(rest) {
		return Rev{}, "", ErrInvalid
	}
	oid, err := r.peelCommit(ctx, ref)
	if err != nil {
		return Rev{}, "", err
	}
	return Rev{Name: name, Ref: ref, OID: oid}, rest, nil
}

// DefaultRev is the branch HEAD points at or, when HEAD does not resolve,
// the first branch by name. A repository without branches has nothing to
// show: ErrEmptyRepo.
func (r *Repo) DefaultRev(ctx context.Context) (Rev, error) {
	refs, err := r.liveRefs(ctx)
	if err != nil {
		return Rev{}, err
	}
	res, err := r.browse(ctx, nil, "symbolic-ref", "--quiet", "HEAD")
	head := strings.TrimSpace(string(res))
	switch {
	case err == nil:
	case gitx.ExitCode(err) == 1: // detached: treated as unset
		head = ""
	default:
		return Rev{}, fmt.Errorf("mirror: repository %d: read HEAD: %w", r.id, err)
	}
	if _, ok := refs[head]; !ok || !strings.HasPrefix(head, headsPrefix) {
		var branches []string
		for name := range refs {
			if strings.HasPrefix(name, headsPrefix) {
				branches = append(branches, name)
			}
		}
		if len(branches) == 0 {
			return Rev{}, ErrEmptyRepo
		}
		sort.Strings(branches)
		head = branches[0]
	}
	oid, err := r.peelCommit(ctx, head)
	if err != nil {
		return Rev{}, err
	}
	return Rev{Name: strings.TrimPrefix(head, headsPrefix), Ref: head, OID: oid}, nil
}

// browse runs one short, capped plumbing command.
func (r *Repo) browse(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := gitx.Cmd{Dir: r.dir, Args: args, Timeout: browseTimeout, MaxStdout: maxBrowseOutput, Env: literalPathspecs}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	res, err := r.store.git.Run(ctx, cmd)
	if errors.Is(err, gitx.ErrOutputTooLarge) {
		return nil, ErrTooLarge
	}
	return res.Stdout, err
}

// liveRefs lists refs/heads/* and refs/tags/* with their targets.
func (r *Repo) liveRefs(ctx context.Context) (map[string]string, error) {
	out, err := r.browse(ctx, nil, "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/", "refs/tags/")
	if err != nil {
		return nil, fmt.Errorf("mirror: repository %d: list refs: %w", r.id, err)
	}
	refs := map[string]string{}
	for line := range strings.SplitSeq(string(out), "\n") {
		if oid, name, ok := strings.Cut(line, " "); ok && isLive(name) {
			refs[name] = oid
		}
	}
	return refs, nil
}

// peelCommit resolves name to the commit it peels to. name is a validated
// 40-hex object ID or a full ref name git itself listed, never request
// text; git's ref name rules exclude every character of the peel suffix.
func (r *Repo) peelCommit(ctx context.Context, name string) (string, error) {
	out, err := r.browse(ctx, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", name+"^{commit}")
	switch {
	case err == nil:
	case gitx.ExitCode(err) == 1: // --verify --quiet: no such commit
		return "", ErrNotFound
	default:
		return "", fmt.Errorf("mirror: repository %d: resolve revision: %w", r.id, err)
	}
	oid := strings.TrimSpace(string(out))
	if !validSHA(oid) {
		return "", fmt.Errorf("mirror: repository %d: resolve revision: unexpected output", r.id)
	}
	return oid, nil
}

// objectType reports the type of an object; ok is false when the
// repository does not have it.
func (r *Repo) objectType(ctx context.Context, oid string) (typ string, ok bool, err error) {
	if !validSHA(oid) {
		return "", false, ErrInvalid
	}
	out, err := r.browse(ctx, []byte(oid+"\n"), "cat-file", "--batch-check=%(objecttype)")
	if err != nil {
		return "", false, fmt.Errorf("mirror: repository %d: check object: %w", r.id, err)
	}
	switch typ = strings.TrimSpace(string(out)); {
	case strings.HasSuffix(typ, " missing"):
		return "", false, nil
	case typ == "blob", typ == "tree", typ == "commit", typ == "tag":
		return typ, true, nil
	}
	return "", false, fmt.Errorf("mirror: repository %d: check object: unexpected output", r.id)
}

// Exists reports whether the repository has the object.
func (r *Repo) Exists(ctx context.Context, oid string) (bool, error) {
	_, ok, err := r.objectType(ctx, oid)
	return ok, err
}
