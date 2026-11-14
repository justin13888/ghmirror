package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strconv"
	"strings"

	"github.com/justin13888/ghmirror/internal/gitx"
)

// MaxTreeEntries is the most entries Tree lists from one directory.
const MaxTreeEntries = 10000

// binarySniffLen is how much of a blob decides whether it is binary: the
// same window git uses.
const binarySniffLen = 8000

// Entry is one entry of a tree.
type Entry struct {
	// Name is the entry's name inside its directory; "" for the root.
	Name string
	// Mode is the octal file mode: 100644, 100755, 120000 (symlink),
	// 040000 (directory) or 160000 (submodule).
	Mode string
	// Type is "blob", "tree" or, for a submodule, "commit".
	Type string
	OID  string
	// Size is the blob's size in bytes; -1 for anything else.
	Size int64
}

// parseTreeEntry reads one `ls-tree -z --long` record:
// "<mode> <type> <oid> <size|->\t<path>".
func parseTreeEntry(rec string) (Entry, string, error) {
	meta, name, ok := strings.Cut(rec, "\t")
	f := strings.Fields(meta)
	if !ok || len(f) != 4 || name == "" {
		return Entry{}, "", errors.New("unexpected ls-tree record")
	}
	e := Entry{Name: path.Base(name), Mode: f[0], Type: f[1], OID: f[2], Size: -1}
	if f[3] != "-" {
		size, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return Entry{}, "", errors.New("unexpected ls-tree size")
		}
		e.Size = size
	}
	return e, name, nil
}

// Stat describes what path is in the tree of a commit; "" is the root tree.
func (r *Repo) Stat(ctx context.Context, commit, p string) (Entry, error) {
	if !validSHA(commit) || !ValidPath(p) {
		return Entry{}, ErrInvalid
	}
	if p == "" {
		out, err := r.browse(ctx, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", commit+"^{tree}")
		switch {
		case err == nil:
			return Entry{Mode: "040000", Type: "tree", OID: strings.TrimSpace(string(out)), Size: -1}, nil
		case gitx.ExitCode(err) == 1:
			return Entry{}, ErrNotFound
		}
		return Entry{}, fmt.Errorf("mirror: repository %d: stat: %w", r.id, err)
	}
	if _, err := r.peelCommit(ctx, commit); err != nil {
		return Entry{}, err
	}
	// The path is a literal pathspec (GIT_LITERAL_PATHSPECS) and comes
	// after the tree, where git no longer looks for options.
	out, err := r.browse(ctx, nil, "ls-tree", "-z", "--long", "--end-of-options", commit, p)
	if err != nil {
		return Entry{}, fmt.Errorf("mirror: repository %d: stat: %w", r.id, err)
	}
	for rec := range strings.SplitSeq(string(out), "\x00") {
		if rec == "" {
			continue
		}
		e, name, err := parseTreeEntry(rec)
		if err != nil {
			return Entry{}, fmt.Errorf("mirror: repository %d: stat: %w", r.id, err)
		}
		if name == p {
			return e, nil
		}
	}
	return Entry{}, ErrNotFound
}

// Tree lists a directory of a commit, directories first, each group by
// name. A path that is not a directory is ErrNotFound; a directory with
// more than MaxTreeEntries entries is ErrTooLarge.
func (r *Repo) Tree(ctx context.Context, commit, p string) ([]Entry, error) {
	dir, err := r.Stat(ctx, commit, p)
	if err != nil {
		return nil, err
	}
	if dir.Type != "tree" || !validSHA(dir.OID) {
		return nil, ErrNotFound
	}
	out, err := r.browse(ctx, nil, "ls-tree", "-z", "--long", "--end-of-options", dir.OID)
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return nil, ErrTooLarge
		}
		return nil, fmt.Errorf("mirror: repository %d: list tree: %w", r.id, err)
	}
	if bytes.Count(out, []byte{0}) > MaxTreeEntries {
		return nil, ErrTooLarge
	}
	var entries []Entry
	for rec := range strings.SplitSeq(string(out), "\x00") {
		if rec == "" {
			continue
		}
		e, _, err := parseTreeEntry(rec)
		if err != nil {
			return nil, fmt.Errorf("mirror: repository %d: list tree: %w", r.id, err)
		}
		entries = append(entries, e)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if di, dj := entries[i].Type == "tree", entries[j].Type == "tree"; di != dj {
			return di
		}
		return entries[i].Name < entries[j].Name
	})
	return entries, nil
}

// readmeNames are the README file names looked for, best first, compared
// case-insensitively.
var readmeNames = []string{"readme.md", "readme.markdown", "readme", "readme.txt", "readme.rst"}

// Readme finds the README of a directory: a regular file (never a symlink)
// with one of the usual names. ok is false when there is none.
func (r *Repo) Readme(ctx context.Context, commit, dir string) (Entry, bool, error) {
	entries, err := r.Tree(ctx, commit, dir)
	if err != nil {
		return Entry{}, false, err
	}
	best := len(readmeNames)
	var found Entry
	for _, e := range entries {
		if e.Type != "blob" || (e.Mode != "100644" && e.Mode != "100755") {
			continue
		}
		lower := strings.ToLower(e.Name)
		for rank, name := range readmeNames[:best] {
			if lower == name {
				best, found = rank, e
				break
			}
		}
	}
	return found, best < len(readmeNames), nil
}

// Blob is a file read through Repo.Blob.
type Blob struct {
	OID  string
	Size int64
	// Data is the whole content; nil when TooLarge.
	Data []byte
	// TooLarge is true when Size exceeds the cap the caller gave.
	TooLarge bool
	// Binary is true when the content looks binary (see IsBinary).
	Binary bool
}

// IsBinary applies git's heuristic to the start of a file: a NUL byte in
// the first 8000 bytes means binary.
func IsBinary(head []byte) bool {
	if len(head) > binarySniffLen {
		head = head[:binarySniffLen]
	}
	return bytes.IndexByte(head, 0) >= 0
}

// Blob reads the file at path in a commit, unless it is larger than limit
// bytes. Anything that is not a blob (a directory, a submodule, nothing) is
// ErrNotFound. A symlink is a blob whose content is its target.
func (r *Repo) Blob(ctx context.Context, commit, p string, limit int64) (Blob, error) {
	e, err := r.Stat(ctx, commit, p)
	if err != nil {
		return Blob{}, err
	}
	if e.Type != "blob" || e.Size < 0 || !validSHA(e.OID) {
		return Blob{}, ErrNotFound
	}
	b := Blob{OID: e.OID, Size: e.Size}
	if e.Size > limit {
		b.TooLarge = true
		return b, nil
	}
	res, err := r.store.git.Run(ctx, gitx.Cmd{
		Dir:       r.dir,
		Args:      []string{"cat-file", "--end-of-options", "blob", e.OID},
		Timeout:   browseTimeout,
		MaxStdout: max(e.Size, 1),
	})
	if err != nil {
		return Blob{}, fmt.Errorf("mirror: repository %d: read blob: %w", r.id, err)
	}
	b.Data = res.Stdout
	if b.Data == nil {
		b.Data = []byte{}
	}
	b.Binary = IsBinary(b.Data)
	return b, nil
}

// StreamBlob writes the whole blob with the given object ID to w. An error
// after the first byte means w holds a truncated file.
func (r *Repo) StreamBlob(ctx context.Context, w io.Writer, oid string) error {
	typ, ok, err := r.objectType(ctx, oid)
	if err != nil {
		return err
	}
	if !ok || typ != "blob" {
		return ErrNotFound
	}
	_, err = r.store.git.Run(ctx, gitx.Cmd{
		Dir:     r.dir,
		Args:    []string{"cat-file", "--end-of-options", "blob", oid},
		Stdout:  w,
		Timeout: streamTimeout,
	})
	if err != nil {
		return fmt.Errorf("mirror: repository %d: stream blob: %w", r.id, err)
	}
	return nil
}
