//go:build unix

package cli

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tree lists every path under dir with its type, mode and size.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		size := info.Size()
		if d.IsDir() {
			size = 0
		}
		fmt.Fprintf(&b, "%s %v %d\n", strings.TrimPrefix(path, dir), info.Mode(), size)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// makeReadOnly takes write permission from everything under dir, as a
// read-only mount of a backup or a volume owned by another user has none.
func makeReadOnly(t *testing.T, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	var dirs []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		return os.Chmod(path, 0o400)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if err := os.Chmod(d, 0o500); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, d := range dirs {
			_ = os.Chmod(d, 0o700) //nolint:gosec // G302: so the temp dir can be removed
		}
	})
}

// A data directory nobody has open and this process cannot write to: the
// read commands give the same answers as next to a live writer, and the
// directory is byte-for-byte what it was. (Next to a live writer, in a
// writable directory, is what every other test of these commands covers.)
func TestReadCommandsOnAReadOnlyDataDirectory(t *testing.T) {
	f := newFixture(t)
	args := [][]string{
		{"refs-at", "acme/widget", rfc(f.then)},
		{"refs-at", "acme/widget", rfc(f.clock.Now())},
		{"export", "acme/widget", "--at", rfc(f.then)},
		{"export", "acme/widget~7", "--at", rfc(f.clock.Now())},
	}
	want := make([]string, len(args))
	for i, a := range args {
		code, out, errOut := f.run(a...)
		if code != ExitOK || out == "" {
			t.Fatalf("%v next to the writer: exit %d, stderr %q", a, code, errOut)
		}
		want[i] = out
	}

	// The writer shuts down cleanly; then the volume is read-only.
	if err := f.state.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.lock.Release(); err != nil {
		t.Fatal(err)
	}
	makeReadOnly(t, f.dir)
	before := tree(t, f.dir)
	if strings.Contains(before, "state.db-wal") || strings.Contains(before, "state.db-shm") {
		t.Fatalf("the closed state DB still has WAL files:\n%s", before)
	}

	for i, a := range args {
		code, out, errOut := f.run(a...)
		if code != ExitOK {
			t.Fatalf("%v on a read-only data directory: exit %d, stderr %q", a, code, errOut)
		}
		if out != want[i] {
			t.Errorf("%v on a read-only data directory answered differently (%d bytes, want %d)", a, len(out), len(want[i]))
		}
	}
	if code, _, errOut := f.run("refs-at", "acme/nope", rfc(f.then)); code != ExitFailure || !strings.Contains(errOut, "unknown repository") {
		t.Errorf("unknown repository on a read-only data directory: exit %d, stderr %q", code, errOut)
	}
	if after := tree(t, f.dir); after != before {
		t.Fatalf("the read commands changed a read-only data directory:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// Times outside what git parses must not be answered with "now".
func TestSnapshotCommandsTimeEdges(t *testing.T) {
	f := newFixture(t)
	for _, at := range []string{
		"1969-12-31T23:59:59Z", "1970-01-01T00:00:00Z", "0001-01-01T00:00:00Z", "1900-06-15T12:00:00+02:00",
		// A fraction of a second before the first snapshot.
		t0.Add(10*time.Second - time.Nanosecond).Format(time.RFC3339Nano),
	} {
		code, out, errOut := f.run("refs-at", "acme/widget", at)
		if code != ExitFailure || out != "" || !strings.Contains(errOut, "has no snapshot at or before") {
			t.Errorf("refs-at %s: exit %d, stdout %q, stderr %q", at, code, out, errOut)
		}
		code, out, errOut = f.run("export", "acme/widget", "--at", at)
		if code != ExitFailure || out != "" || !strings.Contains(errOut, "has no snapshot at or before") {
			t.Errorf("export --at %s: exit %d, %d bytes, stderr %q", at, code, len(out), errOut)
		}
	}
	_, now, _ := f.run("refs-at", "acme/widget", rfc(f.clock.Now()))
	for at, want := range map[string]string{
		t0.Add(10 * time.Second).Format(time.RFC3339Nano):                  f.thenMap(), // the first snapshot's own second
		t0.Add(10*time.Second + time.Millisecond).Format(time.RFC3339Nano): f.thenMap(),
		"2100-01-01T00:00:00Z": now,
		"9999-12-31T23:59:59Z": now,
	} {
		code, out, errOut := f.run("refs-at", "acme/widget", at)
		if code != ExitOK || out != want {
			t.Errorf("refs-at %s: exit %d, stderr %q\n%s\nwant\n%s", at, code, errOut, out, want)
		}
	}
}
