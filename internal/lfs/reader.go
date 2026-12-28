package lfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"

	"github.com/justin13888/ghmirror/internal/state"
)

// Errors a reader of one repository gets for an object.
var (
	// ErrNotFound: the repository does not reference the object. Whether
	// another one does is not said.
	ErrNotFound = errors.New("lfs: the repository references no such object")
	// ErrNotStored: it does, and the object is not mirrored (yet).
	ErrNotStored = errors.New("lfs: the object is not mirrored")
)

// Reader finds objects for readers of a repository. Every lookup names the
// repository, and an object it does not reference does not exist for it.
type Reader struct {
	state   *state.Store
	storage Storage
}

// NewReader returns a Reader. It changes nothing and works in a process that
// is not the writer.
func NewReader(st *state.Store, storage Storage) *Reader {
	return &Reader{state: st, storage: storage}
}

// Find returns the size of a stored object the repository references, else
// ErrNotFound or ErrNotStored.
func (r *Reader) Find(ctx context.Context, repoID int64, oid string) (int64, error) {
	if !ValidOID(oid) {
		return 0, ErrNotFound
	}
	size, referenced, stored, err := r.state.LFSReference(ctx, repoID, oid)
	switch {
	case err != nil:
		return 0, err
	case !referenced:
		return 0, ErrNotFound
	case !stored:
		return size, ErrNotStored
	}
	return size, nil
}

// Open is Find, and opens the object.
func (r *Reader) Open(ctx context.Context, repoID int64, oid string) (io.ReadSeekCloser, error) {
	if _, err := r.Find(ctx, repoID, oid); err != nil {
		return nil, err
	}
	f, err := r.storage.Open(ctx, oid)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: its file is gone", ErrNotStored)
	}
	return f, err
}
