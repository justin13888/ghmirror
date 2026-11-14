package state

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// lockDown makes a directory and its files unwritable, as a read-only mount
// of a backup (or a volume owned by another user) is.
func lockDown(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	for _, name := range dirNames(t, dir) {
		if err := os.Chmod(filepath.Join(dir, name), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

// A database nobody has open, in a directory this process cannot write to:
// reading still works, and creates nothing.
func TestOpenReadOnlyInAnUnwritableDirectory(t *testing.T) {
	w, path := open(t)
	add(t, w, 1, "acme/app")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if got := dirNames(t, dir); !slices.Equal(got, []string{"state.db"}) {
		t.Fatalf("after a clean close the directory holds %v", got)
	}
	lockDown(t, dir)

	ro, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatalf("OpenReadOnly in a read-only directory: %v", err)
	}
	defer func() { _ = ro.Close() }()
	if r, err := ro.Resolve(ctx, "acme/app"); err != nil || r.ID != 1 {
		t.Fatalf("resolve = %+v, %v", r, err)
	}
	if err := ro.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.db.ExecContext(ctx, `UPDATE repos SET size_bytes = 1`); err == nil {
		t.Error("SQLite accepted a write")
	}
	if got := dirNames(t, dir); !slices.Equal(got, []string{"state.db"}) {
		t.Fatalf("OpenReadOnly created files: %v", got)
	}
}

// A live writer whose directory this process cannot write to (another
// user's volume): the WAL and its index exist, so they are read in place.
func TestOpenReadOnlyNextToAWriterInAnUnwritableDirectory(t *testing.T) {
	w, path := open(t)
	add(t, w, 1, "acme/app")
	dir := filepath.Dir(path)
	before := dirNames(t, dir)
	if !slices.Contains(before, "state.db-wal") || !slices.Contains(before, "state.db-shm") {
		t.Fatalf("a live writer has %v", before)
	}
	lockDown(t, dir)

	ro, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatalf("OpenReadOnly next to a writer, read-only directory: %v", err)
	}
	defer func() { _ = ro.Close() }()
	// It sees what the writer committed, including what is only in the WAL.
	if repos, err := ro.ListRepos(ctx, ListFilter{}); err != nil || len(repos) != 1 {
		t.Fatalf("list = %v, %v", repos, err)
	}
	if got := dirNames(t, dir); !slices.Equal(got, before) {
		t.Fatalf("directory changed from %v to %v", before, got)
	}
}

// The file itself is opened read-only even where it could be written: a
// read-only handle cannot change it whatever pragma is set.
func TestOpenReadOnlyOpensTheFileReadOnly(t *testing.T) {
	w, path := open(t)
	add(t, w, 1, "acme/app")
	ro, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	conn, err := ro.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// Lifting the query_only guard does not make the connection writable.
	if _, err := conn.ExecContext(ctx, `PRAGMA query_only = OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE repos SET size_bytes = 1`); err == nil {
		t.Fatal("the read-only store's connection wrote to the database once query_only was off")
	}
	if r, _ := w.GetRepo(ctx, 1); r.SizeBytes != 0 {
		t.Fatalf("the row changed: %+v", r)
	}
}
