//go:build unix

// Package datadir owns the layout of the data directory (docs/spec/02-data-layout.md): where things live, the session key, and the single-writer
// lock.
package datadir

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// SessionKeySize is the length of the session key in bytes.
const SessionKeySize = 32

// ErrLocked is returned by Lock when another process is the writer.
var ErrLocked = errors.New("datadir: another ghmirror process holds the writer lock")

// Layout is the set of paths under one data directory.
type Layout struct {
	// Root is the data directory.
	Root string
	// Internal is <root>/.ghmirror.
	Internal string
	// StateDB is the SQLite file.
	StateDB string
	// LockFile is flock'ed by the single writer.
	LockFile string
	// SessionKeyFile holds the HMAC key for sessions and clone credentials.
	SessionKeyFile string
	// Tmp is TMPDIR for git children and bundle files.
	Tmp string
	// Home is HOME for git children; it stays empty.
	Home string
	// Repos holds <github-repo-id>.git.
	Repos string
	// Archive holds issues, pull requests and releases by repository ID; it
	// is created with the first of them.
	Archive string
}

// Paths computes the layout without touching the filesystem.
func Paths(root string) Layout {
	internal := filepath.Join(root, ".ghmirror")
	return Layout{
		Root:           root,
		Internal:       internal,
		StateDB:        filepath.Join(internal, "state.db"),
		LockFile:       filepath.Join(internal, "lock"),
		SessionKeyFile: filepath.Join(internal, "session.key"),
		Tmp:            filepath.Join(internal, "tmp"),
		Home:           filepath.Join(internal, "home"),
		Repos:          filepath.Join(root, "repos"),
		Archive:        filepath.Join(root, "archive"),
	}
}

// Prepare creates the directories of the layout if they are missing. The
// internal directory is private to the service user: it holds the session
// key and the state DB.
func Prepare(root string) (Layout, error) {
	if !filepath.IsAbs(root) {
		return Layout{}, fmt.Errorf("datadir: %q is not an absolute path", root)
	}
	l := Paths(root)
	for _, d := range []struct {
		path string
		mode fs.FileMode
	}{
		{l.Root, 0o750}, {l.Internal, 0o700}, {l.Tmp, 0o700}, {l.Home, 0o700}, {l.Repos, 0o750},
	} {
		if err := os.MkdirAll(d.path, d.mode); err != nil {
			return Layout{}, fmt.Errorf("datadir: create %s: %w", d.path, err)
		}
	}
	return l, nil
}

// SessionKey returns the session key, generating it on first use. Creation
// is atomic and never overwrites: two processes starting together end up
// with the same key.
func (l Layout) SessionKey() ([]byte, error) {
	key, err := readKey(l.SessionKeyFile)
	if err == nil || !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}
	key = make([]byte, SessionKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("datadir: generate session key: %w", err)
	}
	tmp, err := os.CreateTemp(l.Internal, "session.key.*")
	if err != nil {
		return nil, fmt.Errorf("datadir: create session key: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := writeAndSync(tmp, key); err != nil {
		return nil, fmt.Errorf("datadir: write session key: %w", err)
	}
	// Link fails if the name exists, so a concurrent creator wins cleanly.
	if err := os.Link(tmp.Name(), l.SessionKeyFile); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("datadir: publish session key: %w", err)
	}
	return readKey(l.SessionKeyFile)
}

func writeAndSync(f *os.File, data []byte) error {
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func readKey(path string) ([]byte, error) {
	key, err := os.ReadFile(path) //nolint:gosec // G304: path is derived from the configured data dir
	if err != nil {
		return nil, fmt.Errorf("datadir: read session key: %w", err)
	}
	if len(key) != SessionKeySize {
		return nil, fmt.Errorf("datadir: session key %s has %d bytes, want %d; remove it to generate a new one (this signs everyone out)",
			path, len(key), SessionKeySize)
	}
	return key, nil
}

// CleanTmp empties the temporary directory. Only the writer calls it, at
// startup, when no git child of an earlier process can still be using it.
func (l Layout) CleanTmp() error {
	entries, err := os.ReadDir(l.Tmp)
	if err != nil {
		return fmt.Errorf("datadir: clean %s: %w", l.Tmp, err)
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(l.Tmp, e.Name())); err != nil {
			return fmt.Errorf("datadir: clean %s: %w", l.Tmp, err)
		}
	}
	return nil
}

// Lock is the held single-writer lock.
type Lock struct {
	layout Layout
	mu     sync.Mutex
	f      *os.File // nil once released
}

// held keeps every unreleased Lock reachable. The flock lives exactly as
// long as the file descriptor, and the garbage collector closes the files
// of unreachable *os.File values: without this, a caller that merely
// dropped its *Lock would silently stop being the writer.
var held sync.Map

// Lock takes the exclusive writer lock without waiting. It returns
// ErrLocked when another process (or another handle in this one) has it;
// that holder alone syncs, maintains and prunes, and this process must
// serve read-only. The lock is held until Release, or until the process
// exits, however it exits.
func (l Layout) Lock() (*Lock, error) {
	f, err := os.OpenFile(l.LockFile, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("datadir: open lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // G115: a file descriptor fits in int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("datadir: lock %s: %w", l.LockFile, err)
	}
	k := &Lock{layout: l, f: f}
	held.Store(k, struct{}{})
	return k, nil
}

// Layout returns the layout of the data directory the lock protects.
func (k *Lock) Layout() Layout { return k.layout }

// Held reports whether the lock has not been released.
func (k *Lock) Held() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.f != nil
}

// Release gives the lock up. Releasing twice is an error.
func (k *Lock) Release() error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.f == nil {
		return errors.New("datadir: lock already released")
	}
	err := k.f.Close()
	k.f = nil
	held.Delete(k)
	if err != nil {
		return fmt.Errorf("datadir: release lock: %w", err)
	}
	return nil
}
