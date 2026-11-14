package state

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// errSchema: the database was read, and is not one this binary can use.
// Reading a copy of it would not change that.
var errSchema = errors.New("state: unexpected schema version")

// copyAttempts bounds how often a private copy is retried because the
// files changed while they were being copied.
const copyAttempts = 5

// OpenReadOnly opens an existing database for a process that did not get
// the writer lock. The file is opened read-only and is never changed; if the
// schema is not the one this binary expects, it fails rather than guess.
//
// It works next to a live writer and on a database nobody has open, in a
// directory this process can or cannot write to, whichever of the
// <path>-wal and <path>-shm files are there (a backup may have any of them):
//
//   - In a writable directory, and wherever both or neither of the two
//     files exist, the database is read in place. SQLite creates the pair
//     when it is missing and the directory is writable, and leaves it
//     behind; in a directory that is not writable nothing is created.
//   - Where that is impossible (a -wal without its -shm in a directory that
//     cannot be written: the log cannot be read without building its index)
//     or fails, state.db and its -wal are copied to a private temporary
//     directory outside the data directory and the copy is read, so that
//     what was committed but not yet checkpointed is seen. Close removes it.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("state: open read-only: %w", err)
	}
	var inPlaceErr error
	if dir := filepath.Dir(path); writable(dir) || exists(path+"-wal") == exists(path+"-shm") {
		frozen := !writable(dir) && !exists(path+"-wal")
		s, err := openReadOnlyAt(ctx, path, frozen)
		if err == nil || errors.Is(err, errSchema) {
			return s, err
		}
		inPlaceErr = err
	}
	s, err := openCopy(ctx, path)
	if err != nil {
		return nil, errors.Join(inPlaceErr, err)
	}
	return s, nil
}

// openReadOnlyAt opens the database file at path and checks its schema.
func openReadOnlyAt(ctx context.Context, path string, frozen bool) (*Store, error) {
	db, err := openDB(path, true, frozen)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, readOnly: true}
	migrations, err := loadMigrations()
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	got, err := s.SchemaVersion(ctx)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("state: open read-only %s: %w", path, err)
	}
	if want := migrations[len(migrations)-1].version; got != want {
		_ = db.Close()
		return nil, fmt.Errorf("%w: %s has schema version %d, this binary needs %d; the writer process migrates it", errSchema, path, got, want)
	}
	return s, nil
}

// openCopy reads a private copy of the database and its write-ahead log.
// The copy lives in a fresh directory only this user can enter, where
// SQLite can build the index it needs to read the log.
func openCopy(ctx context.Context, path string) (*Store, error) {
	scratch, err := os.MkdirTemp("", "ghmirror-state-*")
	if err != nil {
		return nil, fmt.Errorf("state: open read-only %s: %w", path, err)
	}
	copied := filepath.Join(scratch, filepath.Base(path))
	hasWAL, err := copyStable(path, copied)
	if err != nil {
		_ = os.RemoveAll(scratch)
		return nil, fmt.Errorf("state: copy %s to read it: %w", path, err)
	}
	s, err := openReadOnlyAt(ctx, copied, !hasWAL)
	if err != nil {
		_ = os.RemoveAll(scratch)
		return nil, err
	}
	s.scratch = scratch
	return s, nil
}

// copyStable copies the database and, when there is one, its -wal, and
// reports whether there was one. A copy taken while a writer checkpoints
// would pair a database with the wrong log, so it is taken again until
// neither file changed while it was read.
func copyStable(src, dst string) (hasWAL bool, err error) {
	for range copyAttempts {
		before := fingerprint(src)
		hasWAL = false
		for _, suffix := range []string{"", "-wal"} {
			err := copyFile(src+suffix, dst+suffix)
			switch {
			case suffix != "" && errors.Is(err, fs.ErrNotExist):
				if err := os.Remove(dst + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return false, err
				}
			case err != nil:
				return false, err
			case suffix != "":
				hasWAL = true
			}
		}
		if fingerprint(src) == before {
			return hasWAL, nil
		}
	}
	return false, errors.New("the database kept changing while it was copied")
}

// fingerprint is the size and modification time of the database and its
// -wal: what a commit or a checkpoint changes.
func fingerprint(path string) string {
	out := ""
	for _, suffix := range []string{"", "-wal"} {
		if info, err := os.Stat(path + suffix); err == nil {
			out += fmt.Sprintf("%d@%d;", info.Size(), info.ModTime().UnixNano())
		} else {
			out += "-;"
		}
	}
	return out
}

func copyFile(src, dst string) (err error) {
	in, err := os.Open(src) //nolint:gosec // G304: the state DB of the configured data dir
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // G304: inside a directory this process just created
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
