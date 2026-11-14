// Package state is the SQLite store of operational state: which
// repositories exist, how their syncs are going, and which names resolve to
// them (docs/spec/06-state.md). History lives in git, never here.
package state

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	_ "modernc.org/sqlite" // the pure-Go SQLite driver, registered as "sqlite"

	"github.com/justin13888/ghmirror/internal/datadir"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// Errors callers match on.
var (
	// ErrNotFound: no such repository, name or key.
	ErrNotFound = errors.New("state: not found")
	// ErrReadOnly: a write was attempted through a read-only store.
	ErrReadOnly = errors.New("state: store is read-only (this process is not the writer)")
)

const (
	metaSchemaVersion = "schema_version"
	busyTimeoutMillis = 10000
)

// Store is a handle on the state database.
type Store struct {
	db       *sql.DB
	readOnly bool
	// lock is the writer lock a writable store was opened with.
	lock *datadir.Lock
}

// Open opens (creating if needed) the state database of the data directory
// the held single-writer lock protects, and applies pending migrations.
// There is no other way to get a writable store: a process that did not get
// the lock uses OpenReadOnly. The store keeps the lock alive, and refuses
// writes with ErrReadOnly once the lock has been released.
func Open(ctx context.Context, lock *datadir.Lock) (*Store, error) {
	if lock == nil {
		return nil, errors.New("state: a writable store needs the held writer lock; use OpenReadOnly without it")
	}
	if !lock.Held() {
		return nil, errors.New("state: the writer lock has been released")
	}
	s, err := openWritable(ctx, lock.Layout().StateDB)
	if err != nil {
		return nil, err
	}
	s.lock = lock
	return s, nil
}

// openWritable is Open without the lock, for this package's own tests of
// the schema and the queries.
func openWritable(ctx context.Context, path string) (*Store, error) {
	db, err := openDB(path, false)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("state: migrate %s: %w", path, err)
	}
	return s, nil
}

// OpenReadOnly opens an existing database for a process that did not get
// the writer lock. The file is opened read-only and is never changed; if the
// schema is not the one this binary expects, it fails rather than guess.
//
// It works next to a live writer and on a database nobody has open, in a
// directory this process can or cannot write to. The only thing it may
// create is SQLite's own transient <path>-wal and <path>-shm pair, and only
// when they are missing and the directory is writable; in a directory that
// is not writable it creates nothing.
func OpenReadOnly(ctx context.Context, path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("state: open read-only: %w", err)
	}
	db, err := openDB(path, true)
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
		return nil, fmt.Errorf("state: %s has schema version %d, this binary needs %d; the writer process migrates it", path, got, want)
	}
	return s, nil
}

func openDB(path string, readOnly bool) (*sql.DB, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout("+strconv.Itoa(busyTimeoutMillis)+")")
	q.Add("_pragma", "foreign_keys(ON)")
	if readOnly {
		q.Add("_pragma", "query_only(ON)")
		// Open the file itself read-only: the store must be unable to
		// change it, not merely unwilling.
		q.Set("mode", "ro")
		if immutable(path) {
			q.Set("immutable", "1")
		}
	} else {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(NORMAL)")
		// Take the write lock at BEGIN: a transaction that reads and then
		// writes would otherwise fail with SQLITE_BUSY instead of waiting.
		q.Set("_txlock", "immediate")
	}
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: q.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("state: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(4)
	return db, nil
}

// immutable reports whether the database can only be read as a frozen
// file. A WAL-mode database needs its -wal and -shm files even to be read;
// SQLite creates them when they are missing, which it cannot do in a
// directory this process may not write to (a read-only mount of a backup,
// another user's volume). When neither file exists there, no writer has the
// database open and none can appear, so reading the file without locking or
// change detection is safe. In every other case the files exist or can be
// created, and a concurrent writer is handled the normal way.
func immutable(path string) bool {
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Lstat(path + suffix); err == nil {
			return false
		}
	}
	return !writable(filepath.Dir(path))
}

// Close releases the database.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("state: close: %w", err)
	}
	return nil
}

// ReadOnly reports whether the store refuses writes: it was opened
// read-only, or the writer lock it was opened with has been released.
func (s *Store) ReadOnly() bool { return s.readOnly || (s.lock != nil && !s.lock.Held()) }

// Ping checks that the database answers; readiness uses it.
func (s *Store) Ping(ctx context.Context) error {
	var one int
	if err := s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("state: ping: %w", err)
	}
	return nil
}

type migration struct {
	version int
	name    string
	sql     string
}

// loadMigrations reads the embedded NNNN_name.sql files in version order.
func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("state: read migrations: %w", err)
	}
	var out []migration
	for _, e := range entries {
		prefix, _, ok := strings.Cut(e.Name(), "_")
		version, err := strconv.Atoi(prefix)
		if !ok || err != nil || version <= 0 {
			return nil, fmt.Errorf("state: migration %q is not named NNNN_name.sql", e.Name())
		}
		body, err := fs.ReadFile(migrationFS, "migrations/"+e.Name())
		if err != nil {
			return nil, fmt.Errorf("state: read migration %s: %w", e.Name(), err)
		}
		out = append(out, migration{version: version, name: e.Name(), sql: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i, m := range out {
		if m.version != i+1 {
			return nil, fmt.Errorf("state: migrations are not numbered 1..n without gaps (found %s)", m.name)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("state: no migrations embedded")
	}
	return out, nil
}

// migrate brings the schema to the newest version, one transaction per
// migration, recording the version in meta.
func (s *Store) migrate(ctx context.Context) error {
	migrations, err := loadMigrations()
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx,
		`CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) STRICT, WITHOUT ROWID`); err != nil {
		return err
	}
	current, err := s.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	if latest := migrations[len(migrations)-1].version; current > latest {
		return fmt.Errorf("schema version %d is newer than this binary understands (%d); refusing to touch it", current, latest)
	}
	for _, m := range migrations[current:] {
		err := s.tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				return err
			}
			return setMeta(ctx, tx, metaSchemaVersion, strconv.Itoa(m.version))
		})
		if err != nil {
			return fmt.Errorf("apply %s: %w", m.name, err)
		}
	}
	return nil
}

// SchemaVersion returns the version of the last applied migration; 0 for a
// database without any.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	v, ok, err := s.Meta(ctx, metaSchemaVersion)
	if err != nil || !ok {
		return 0, err
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("state: schema version %q is not a number", v)
	}
	return n, nil
}

// Meta returns a small stored value.
func (s *Store) Meta(ctx context.Context, key string) (value string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("state: read meta %s: %w", key, err)
	}
	return value, true, nil
}

// SetMeta stores a small value.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	if key == metaSchemaVersion {
		return errors.New("state: the schema version is managed by migrations")
	}
	return s.tx(ctx, func(tx *sql.Tx) error { return setMeta(ctx, tx, key, value) })
}

func setMeta(ctx context.Context, tx *sql.Tx, key, value string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// tx runs fn in a write transaction.
func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	if s.ReadOnly() {
		return ErrReadOnly
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("state: begin: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		if errors.Is(err, ErrNotFound) {
			return err
		}
		return fmt.Errorf("state: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("state: commit: %w", err)
	}
	return nil
}
