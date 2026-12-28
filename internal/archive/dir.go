package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/justin13888/ghmirror/internal/state"
)

// Dir keeps the files of the archive, by numeric ID only:
//
//	<root>/<repo-id>/<kind>/<number>/<version>.json
//	<root>/<repo-id>/assets/<asset-id>
//
// A file is written in tmp, on the same volume, and renamed into place.
type Dir struct{ root, tmp string }

// NewDir returns the storage in root. It creates nothing.
func NewDir(root, tmp string) *Dir { return &Dir{root: root, tmp: tmp} }

func num(n int64) string { return strconv.FormatInt(n, 10) }

func (d *Dir) repo(repoID int64) string { return filepath.Join(d.root, num(repoID)) }

func (d *Dir) version(repoID int64, kind state.ArchiveKind, number int64, version int) string {
	return filepath.Join(d.repo(repoID), string(kind), num(number), strconv.Itoa(version)+".json")
}

func (d *Dir) asset(repoID, id int64) string {
	return filepath.Join(d.repo(repoID), "assets", num(id))
}

// Read returns a version.
func (d *Dir) Read(repoID int64, kind state.ArchiveKind, number int64, version int) (*Document, error) {
	raw, err := os.ReadFile(d.version(repoID, kind, number, version))
	if err != nil {
		return nil, fmt.Errorf("archive: read document: %w", err)
	}
	var doc Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("archive: read document: %w", err)
	}
	if doc.Format != Format || doc.Kind != kind || (kind == state.ArchiveRelease) != (doc.Release != nil) || (doc.Thread == nil) != (doc.Release != nil) {
		return nil, fmt.Errorf("archive: %s %d of repository %d is not a document of format %d", kind, number, repoID, Format)
	}
	return &doc, nil
}

// write stores a version and returns its size.
func (d *Dir) write(doc *Document, number int64, version int) (int64, error) {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return 0, fmt.Errorf("archive: write document: %w", err)
	}
	raw = append(raw, '\n')
	f, err := os.CreateTemp(d.tmp, "archive-*")
	if err != nil {
		return 0, fmt.Errorf("archive: write document: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(raw)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return 0, fmt.Errorf("archive: write document: %w", err)
	}
	return int64(len(raw)), d.place(f.Name(), d.version(doc.RepoID, doc.Kind, number, version))
}

// errContent marks an asset that is not what upstream says it is.
var errContent = errors.New("the content is not what the release says")

// receive stores the content of an asset after checking it against its size
// and, where upstream gives one, its SHA-256.
func (d *Dir) receive(ctx context.Context, repoID int64, a Asset, content io.Reader) error {
	f, err := os.CreateTemp(d.tmp, "archive-*")
	if err != nil {
		return fmt.Errorf("archive: receive asset: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	hash := sha256.New()
	// One byte more than announced is enough to know there is too much.
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(content, a.Size+1))
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
	case err == nil && n != a.Size:
		err = fmt.Errorf("%w: received %d bytes or more, expected %d", errContent, n, a.Size)
	case err == nil && a.Digest != "" && a.Digest != "sha256:"+hex.EncodeToString(hash.Sum(nil)):
		err = fmt.Errorf("%w: its SHA-256 is another", errContent)
	}
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("archive: receive asset: %w", err)
	}
	return d.place(f.Name(), d.asset(repoID, a.ID))
}

// place renames a finished file into place and makes that durable.
func (d *Dir) place(tmp, path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("archive: store: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("archive: store: %w", err)
	}
	// Any of the directories above it may be new too.
	for ; len(dir) >= len(d.root); dir = filepath.Dir(dir) {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return syncDir(filepath.Dir(d.root))
}

func syncDir(dir string) error {
	f, err := os.Open(dir) //nolint:gosec // G304: built from the configured directory and numeric IDs
	if err != nil {
		return fmt.Errorf("archive: open %s for sync: %w", dir, err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("archive: sync %s: %w", dir, err)
	}
	return nil
}

// OpenAsset opens a stored asset.
func (d *Dir) OpenAsset(repoID, id int64) (*os.File, error) {
	f, err := os.Open(d.asset(repoID, id))
	if err != nil {
		return nil, fmt.Errorf("archive: open asset: %w", err)
	}
	return f, nil
}

// remove deletes the file of a version or an asset, and the directory of an
// item with its last version; what is not there is no error.
func (d *Dir) remove(v state.ArchiveRef) error {
	path := d.asset(v.RepoID, v.Number)
	if v.Kind != "" {
		path = d.version(v.RepoID, v.Kind, v.Number, v.Version)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("archive: remove: %w", err)
	}
	if v.Kind != "" {
		_ = os.Remove(filepath.Dir(path)) // refused while it is not empty
	}
	return nil
}

// removeRepo deletes everything of a repository.
func (d *Dir) removeRepo(repoID int64) error {
	if err := os.RemoveAll(d.repo(repoID)); err != nil {
		return fmt.Errorf("archive: remove: %w", err)
	}
	return nil
}
