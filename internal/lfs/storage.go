package lfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/justin13888/ghmirror/internal/state"
)

// Storage keeps objects by OID. Dir is the only one there is; the interface
// is what another one (an object store) would have to do.
type Storage interface {
	// Stage receives the content of an object and verifies it against its
	// size and OID. Nothing can be read from it until it is committed.
	Stage(ctx context.Context, o state.LFSObject, content io.Reader) (Staged, error)
	// Open returns a stored object, or fs.ErrNotExist.
	Open(ctx context.Context, oid string) (io.ReadSeekCloser, error)
	// Size returns the size of a stored object, or fs.ErrNotExist.
	Size(ctx context.Context, oid string) (int64, error)
	// Delete removes an object; one that is not there is no error.
	Delete(ctx context.Context, oid string) error
	// Each calls fn for every stored object, in no particular order. fn may
	// delete the object.
	Each(ctx context.Context, fn func(state.LFSObject) error) error
	// Clean removes what an interrupted Stage left behind. Only the writer
	// calls it, before it stages anything.
	Clean(ctx context.Context) error
}

// Staged is a received and verified object.
type Staged interface {
	// Commit makes the object durable and readable.
	Commit() error
	// Discard drops it; after a Commit it does nothing.
	Discard()
}

// errContent marks content that is not the object it was said to be.
var errContent = errors.New("the content does not match the object")

// staging names the files in tmp/ that receive an object. It says whose they
// are: the directory may have been there before, with a tmp/ of its own.
const staging = "ghmirror-object-"

// Dir stores objects in a directory: objects/ab/cd/<oid>, received in tmp/
// next to it and renamed into place.
type Dir struct {
	objects, tmp string
}

// NewDir returns the storage in root. It creates nothing: see Prepare.
func NewDir(root string) *Dir {
	return &Dir{objects: filepath.Join(root, "objects"), tmp: filepath.Join(root, "tmp")}
}

// Prepare creates the directories if they are missing.
func (d *Dir) Prepare() error {
	for _, dir := range []string{d.objects, d.tmp} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("lfs: create %s: %w", dir, err)
		}
	}
	return nil
}

// path is where an object is. The OID is checked here, whoever calls: it is
// the only thing that ever varies in it.
func (d *Dir) path(oid string) (string, error) {
	if !ValidOID(oid) {
		return "", errors.New("lfs: invalid object ID")
	}
	return d.at(oid), nil
}

func (d *Dir) at(oid string) string { return filepath.Join(d.objects, oid[:2], oid[2:4], oid) }

type stagedFile struct {
	d    *Dir
	tmp  string
	path string
}

// Stage implements Storage.
func (d *Dir) Stage(ctx context.Context, o state.LFSObject, content io.Reader) (_ Staged, err error) {
	path, err := d.path(o.OID)
	if err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(d.tmp, staging+"*")
	if err != nil {
		return nil, fmt.Errorf("lfs: receive object: %w", err)
	}
	s := &stagedFile{d: d, tmp: f.Name(), path: path}
	defer func() {
		if err != nil {
			_ = f.Close()
			s.Discard()
		}
	}()
	hash := sha256.New()
	// One byte more than announced is enough to know there is too much.
	n, err := io.Copy(io.MultiWriter(f, hash), io.LimitReader(content, o.Size+1))
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		return nil, fmt.Errorf("lfs: receive object: %w", err)
	case n != o.Size:
		return nil, fmt.Errorf("%w: received %d bytes or more, expected %d", errContent, n, o.Size)
	case hex.EncodeToString(hash.Sum(nil)) != o.OID:
		return nil, fmt.Errorf("%w: its SHA-256 is another", errContent)
	}
	if err := f.Sync(); err != nil {
		return nil, fmt.Errorf("lfs: receive object: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("lfs: receive object: %w", err)
	}
	return s, nil
}

// Commit implements Staged.
func (s *stagedFile) Commit() error {
	shard := filepath.Dir(s.path)
	if err := os.MkdirAll(shard, 0o750); err != nil {
		return fmt.Errorf("lfs: store object: %w", err)
	}
	if err := os.Rename(s.tmp, s.path); err != nil {
		return fmt.Errorf("lfs: store object: %w", err)
	}
	s.tmp = ""
	// The shard may be new, and its parent too.
	for _, dir := range []string{shard, filepath.Dir(shard), s.d.objects} {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

// Discard implements Staged.
func (s *stagedFile) Discard() {
	if s.tmp != "" {
		_ = os.Remove(s.tmp)
		s.tmp = ""
	}
}

func syncDir(dir string) error {
	f, err := os.Open(dir) //nolint:gosec // G304: built from the configured directory and a checked OID
	if err != nil {
		return fmt.Errorf("lfs: open %s for sync: %w", dir, err)
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return fmt.Errorf("lfs: sync %s: %w", dir, err)
	}
	return nil
}

// Open implements Storage.
func (d *Dir) Open(_ context.Context, oid string) (io.ReadSeekCloser, error) {
	path, err := d.path(oid)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path) //nolint:gosec // G304: built from the configured directory and a checked OID
	if err != nil {
		return nil, fmt.Errorf("lfs: open object: %w", err)
	}
	return f, nil
}

// Size implements Storage.
func (d *Dir) Size(_ context.Context, oid string) (int64, error) {
	path, err := d.path(oid)
	if err != nil {
		return 0, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("lfs: measure object: %w", err)
	}
	return info.Size(), nil
}

// Delete implements Storage.
func (d *Dir) Delete(_ context.Context, oid string) error {
	path, err := d.path(oid)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("lfs: remove object: %w", err)
	}
	return nil
}

// Each implements Storage. Files that are not named like an object are not
// ghmirror's and are left alone.
func (d *Dir) Each(ctx context.Context, fn func(state.LFSObject) error) error {
	err := filepath.WalkDir(d.objects, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		oid := e.Name()
		if !ValidOID(oid) || path != d.at(oid) || !e.Type().IsRegular() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		return fn(state.LFSObject{OID: oid, Size: info.Size()})
	})
	if err != nil {
		return fmt.Errorf("lfs: list objects: %w", err)
	}
	return nil
}

// Clean implements Storage. Whatever Stage did not create is left alone.
func (d *Dir) Clean(context.Context) error {
	entries, err := os.ReadDir(d.tmp)
	if err != nil {
		return fmt.Errorf("lfs: clean %s: %w", d.tmp, err)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasPrefix(e.Name(), staging) {
			continue
		}
		if err := os.Remove(filepath.Join(d.tmp, e.Name())); err != nil {
			return fmt.Errorf("lfs: clean %s: %w", d.tmp, err)
		}
	}
	return nil
}
