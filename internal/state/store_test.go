package state

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

var (
	ctx = context.Background()
	t0  = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := openWritable(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func add(t *testing.T, s *Store, id int64, name string) Repo {
	t.Helper()
	r, _, err := s.UpsertRepo(ctx, Discovered{ID: id, InstallationID: 1, FullName: name}, StatusPending, t0)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestOpenMigratesAndUsesWAL(t *testing.T) {
	s, path := open(t)
	v, err := s.SchemaVersion(ctx)
	if err != nil || v != 1 {
		t.Fatalf("schema version = %d, %v", v, err)
	}
	var mode string
	if err := s.db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q, %v", mode, err)
	}
	var timeout, fk int
	if err := s.db.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&timeout); err != nil || timeout != busyTimeoutMillis {
		t.Fatalf("busy_timeout = %d, %v", timeout, err)
	}
	if err := s.db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys = %d, %v", fk, err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if s.ReadOnly() {
		t.Fatal("writer store claims to be read-only")
	}

	// Reopening keeps the data and applies nothing twice.
	add(t, s, 1, "acme/app")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := openWritable(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = again.Close() }()
	if r, err := again.GetRepo(ctx, 1); err != nil || r.FullName != "acme/app" {
		t.Fatalf("after reopen: %+v, %v", r, err)
	}
}

func TestOpenRefusesNewerSchema(t *testing.T) {
	s, path := open(t)
	if _, err := s.db.ExecContext(ctx, `UPDATE meta SET value = '99' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err := openWritable(ctx, path); err == nil {
		t.Fatal("opened a database with a newer schema")
	}
	if _, err := OpenReadOnly(ctx, path); err == nil {
		t.Fatal("opened read-only a database with a different schema")
	}
}

func TestOpenErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := openWritable(ctx, filepath.Join(dir, "missing-dir", "state.db")); err == nil {
		t.Error("opened a database in a missing directory")
	}
	if _, err := OpenReadOnly(ctx, filepath.Join(dir, "state.db")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("read-only open of a missing file: %v", err)
	}
	garbage := filepath.Join(dir, "garbage.db")
	if err := os.WriteFile(garbage, []byte("this is not a database, not even close"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openWritable(ctx, garbage); err == nil {
		t.Error("opened a file that is not a database")
	}
	if _, err := OpenReadOnly(ctx, garbage); err == nil {
		t.Error("opened read-only a file that is not a database")
	}
	// A database without our schema (version 0) is not servable read-only.
	empty := filepath.Join(dir, "empty.db")
	db, err := sql.Open("sqlite", empty)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if _, err := OpenReadOnly(ctx, empty); err == nil {
		t.Error("opened read-only a database that was never migrated")
	}
}

func TestMeta(t *testing.T) {
	s, _ := open(t)
	if _, ok, err := s.Meta(ctx, "last_cycle"); ok || err != nil {
		t.Fatalf("unset key: ok=%v err=%v", ok, err)
	}
	for _, v := range []string{"one", "two"} {
		if err := s.SetMeta(ctx, "last_cycle", v); err != nil {
			t.Fatal(err)
		}
		if got, ok, err := s.Meta(ctx, "last_cycle"); !ok || err != nil || got != v {
			t.Fatalf("Meta = %q, %v, %v", got, ok, err)
		}
	}
	if err := s.SetMeta(ctx, metaSchemaVersion, "7"); err == nil {
		t.Fatal("SetMeta overwrote the schema version")
	}
}

func TestReadOnlyStore(t *testing.T) {
	w, path := open(t)
	add(t, w, 1, "acme/app")
	ro, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	if !ro.ReadOnly() {
		t.Fatal("ReadOnly() = false")
	}

	// Reads work and see the writer's later commits.
	add(t, w, 2, "acme/lib")
	if repos, err := ro.ListRepos(ctx, ListFilter{}); err != nil || len(repos) != 2 {
		t.Fatalf("read-only list = %v, %v", repos, err)
	}
	if r, err := ro.Resolve(ctx, "ACME/App"); err != nil || r.ID != 1 {
		t.Fatalf("read-only resolve = %+v, %v", r, err)
	}

	// Every write is refused.
	writes := map[string]error{
		"UpsertRepo":     second(ro.UpsertRepo(ctx, Discovered{ID: 3, InstallationID: 1, FullName: "a/b"}, StatusPending, t0)),
		"SetStatus":      ro.SetStatus(ctx, 1, StatusOK, t0),
		"RecordSuccess":  ro.RecordSuccess(ctx, 1, t0, 10),
		"RecordFailure":  second2(ro.RecordFailure(ctx, 1, t0, "x", t0)),
		"SetNextAttempt": ro.SetNextAttempt(ctx, 1, t0),
		"SetSize":        ro.SetSize(ctx, 1, 5),
		"IncrementMiss":  second2(ro.IncrementMissing(ctx, 1)),
		"ResetMissing":   ro.ResetMissing(ctx, 1),
		"SetMeta":        ro.SetMeta(ctx, "k", "v"),
	}
	for name, err := range writes {
		if !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s through a read-only store: %v", name, err)
		}
	}
	// And the engine itself refuses, should a code path forget the check.
	if _, err := ro.db.ExecContext(ctx, `UPDATE repos SET size_bytes = 1`); err == nil {
		t.Error("SQLite accepted a write on the read-only connection")
	}
	if r, _ := w.GetRepo(ctx, 1); r.Status != StatusPending || r.SizeBytes != 0 {
		t.Errorf("a refused write changed the row: %+v", r)
	}
}

func second(_ Repo, _ bool, err error) error { return err }
func second2(_ int, err error) error         { return err }

// Concurrent writers and readers do not fail with SQLITE_BUSY.
func TestConcurrentAccess(t *testing.T) {
	s, path := open(t)
	ro, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	for id := int64(1); id <= 8; id++ {
		add(t, s, id, "acme/r"+string(rune('a'+id)))
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for id := int64(1); id <= 8; id++ {
		wg.Go(func() {
			for i := range 20 {
				if i%2 == 0 {
					if err := s.RecordSuccess(ctx, id, t0, int64(i)); err != nil {
						errs <- err
					}
				} else if _, err := s.RecordFailure(ctx, id, t0, "boom", t0); err != nil {
					errs <- err
				}
				if _, err := ro.ListRepos(ctx, ListFilter{}); err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
