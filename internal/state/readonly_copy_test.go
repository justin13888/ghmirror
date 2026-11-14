package state

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// backup copies the files of a live database, as a volume snapshot or a
// plain `cp` of a running deployment does: repository 1 is in state.db,
// repository 2 only in the write-ahead log, not yet checkpointed.
func backup(t *testing.T, suffixes ...string) string {
	t.Helper()
	w, path := open(t)
	add(t, w, 1, "acme/app")
	if _, err := w.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	add(t, w, 2, "acme/wal-only")
	dir := t.TempDir()
	for _, suffix := range suffixes {
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if suffix == "-wal" && len(data) == 0 {
			t.Fatal("the WAL is empty: repository 2 was checkpointed")
		}
		if err := os.WriteFile(filepath.Join(dir, "state.db"+suffix), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "state.db")
}

// Every shape a backup of the state DB can have, on a directory this
// process can and cannot write to: reading works, what was committed to
// the WAL is visible wherever the WAL was backed up, an unwritable
// directory is left exactly as it was, and no private copy outlives Close.
func TestOpenReadOnlyOnEveryShapeOfBackup(t *testing.T) {
	for _, files := range [][]string{{""}, {"", "-wal"}, {"", "-wal", "-shm"}} {
		for _, readOnlyDir := range []bool{true, false} {
			t.Run(fmt.Sprintf("files=%q,readOnlyDir=%v", files, readOnlyDir), func(t *testing.T) {
				path := backup(t, files...)
				dir := filepath.Dir(path)
				if readOnlyDir {
					lockDown(t, dir)
				}
				before := dirNames(t, dir)
				tmp := t.TempDir()
				t.Setenv("TMPDIR", tmp)

				ro, err := OpenReadOnly(ctx, path)
				if err != nil {
					t.Fatalf("OpenReadOnly: %v", err)
				}
				closed := false
				defer func() {
					if !closed {
						_ = ro.Close()
					}
				}()
				if err := ro.Ping(ctx); err != nil {
					t.Fatal(err)
				}
				if r, err := ro.Resolve(ctx, "acme/app"); err != nil || r.ID != 1 {
					t.Errorf("the checkpointed repository: %+v, %v", r, err)
				}
				want := []int64{1}
				if slices.Contains(files, "-wal") {
					want = append(want, 2)
				}
				repos, err := ro.ListRepos(ctx, ListFilter{})
				if err != nil {
					t.Fatal(err)
				}
				var got []int64
				for _, r := range repos {
					got = append(got, r.ID)
				}
				if !slices.Equal(got, want) {
					t.Errorf("repositories = %v, want %v (2 is committed, but only in the WAL)", got, want)
				}
				if !ro.ReadOnly() {
					t.Error("the store is not read-only")
				}
				if _, _, err := ro.UpsertRepo(ctx, Discovered{ID: 3, FullName: "acme/new"}, StatusPending, t0); err == nil {
					t.Error("a read-only store accepted a write")
				}
				if readOnlyDir {
					if after := dirNames(t, dir); !slices.Equal(after, before) {
						t.Errorf("an unwritable directory changed from %v to %v", before, after)
					}
				}
				closed = true
				if err := ro.Close(); err != nil {
					t.Fatal(err)
				}
				if left := dirNames(t, tmp); len(left) != 0 {
					t.Errorf("Close left %v in the temporary directory", left)
				}
			})
		}
	}
}

// A schema this binary does not know is refused, from a private copy too.
func TestOpenReadOnlyCopyStillChecksTheSchema(t *testing.T) {
	w, path := open(t)
	add(t, w, 1, "acme/app")
	if _, err := w.db.ExecContext(ctx, `UPDATE meta SET value = '99' WHERE key = 'schema_version'`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "state.db"+suffix), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lockDown(t, dir)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	if ro, err := OpenReadOnly(ctx, filepath.Join(dir, "state.db")); err == nil {
		_ = ro.Close()
		t.Fatal("a database with schema version 99 was opened")
	}
	if left := dirNames(t, tmp); len(left) != 0 {
		t.Errorf("a refused open left %v in the temporary directory", left)
	}
}
