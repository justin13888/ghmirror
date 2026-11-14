//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A backup taken from a running deployment has a state.db-wal and, copied
// file by file, often no state.db-shm. Restored read-only, the read
// commands still answer, from what the WAL holds too, and change nothing.
func TestReadCommandsOnAReadOnlyBackupWithAWALButNoSHM(t *testing.T) {
	f := newFixture(t) // the writer is live: the WAL holds what it committed
	args := [][]string{
		{"refs-at", "acme/widget", rfc(f.then)},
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
	// The backup: state.db and its -wal as they are under a live writer,
	// without the -shm, which is not durable state. (Closing the writer
	// would checkpoint and remove the log, so the files are put back.)
	internal := filepath.Join(f.dir, ".ghmirror")
	saved := map[string][]byte{}
	for _, name := range []string{"state.db", "state.db-wal"} {
		data, err := os.ReadFile(filepath.Join(internal, name))
		if err != nil || len(data) == 0 {
			t.Fatalf("a live writer's %s: %d bytes, %v", name, len(data), err)
		}
		saved[name] = data
	}
	if err := f.state.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.lock.Release(); err != nil {
		t.Fatal(err)
	}
	for name, data := range saved {
		if err := os.WriteFile(filepath.Join(internal, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(internal, "state.db-shm")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	makeReadOnly(t, f.dir)
	before := tree(t, f.dir)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)

	for i, a := range args {
		code, out, errOut := f.run(a...)
		if code != ExitOK {
			t.Fatalf("%v on a read-only backup with a WAL and no SHM: exit %d, stderr %q", a, code, errOut)
		}
		if out != want[i] {
			t.Errorf("%v answered differently (%d bytes, want %d)", a, len(out), len(want[i]))
		}
	}
	if after := tree(t, f.dir); after != before {
		t.Fatalf("the read commands changed a read-only data directory:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
		t.Errorf("the read commands left %d entries in the temporary directory (%v)", len(left), err)
	}
}

// The state DB is operational state: without it the history is all still
// there, and the read commands reach it by repository ID.
func TestReadCommandsWithoutAStateDB(t *testing.T) {
	f := newFixture(t)
	code, want, errOut := f.run("refs-at", "acme/widget", rfc(f.then))
	if code != ExitOK {
		t.Fatalf("refs-at with the state DB: exit %d, stderr %q", code, errOut)
	}
	// By ID alone works with the state DB too, and names the repository.
	code, out, errOut := f.run("refs-at", "~7", rfc(f.then))
	if code != ExitOK || out != want || !strings.HasPrefix(errOut, "Acme/Widget (id 7): snapshot ") {
		t.Errorf("refs-at ~7 with the state DB: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if code, _, errOut := f.run("refs-at", "~999", rfc(f.then)); code != ExitFailure || !strings.Contains(errOut, "unknown repository") {
		t.Errorf("refs-at ~999 with the state DB: exit %d, stderr %q", code, errOut)
	}

	if err := f.state.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(filepath.Join(f.dir, ".ghmirror", "state.db"+suffix)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	before := tree(t, f.dir)

	for _, ref := range []string{"~7", "acme/widget~7"} {
		code, out, errOut := f.run("refs-at", ref, rfc(f.then))
		if code != ExitOK || out != want || !strings.Contains(errOut, "(id 7): snapshot ") {
			t.Errorf("refs-at %s without a state DB: exit %d, stdout %q, stderr %q", ref, code, out, errOut)
		}
	}
	code, bundle, errOut := f.run("export", "~7", "--at", rfc(f.then))
	if code != ExitOK || !strings.HasPrefix(bundle, "# v2 git bundle") && !strings.HasPrefix(bundle, "# v3 git bundle") {
		t.Errorf("export ~7 without a state DB: exit %d, %d bytes, stderr %q", code, len(bundle), errOut)
	}
	// A name cannot be resolved; the error says what to do instead.
	code, out, errOut = f.run("refs-at", "acme/widget", rfc(f.then))
	if code != ExitFailure || out != "" || !strings.Contains(errOut, "~<id>") || !strings.Contains(errOut, "7.git") && !strings.Contains(errOut, "<id>.git") {
		t.Errorf("refs-at by name without a state DB: exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if code, _, errOut := f.run("refs-at", "~8", rfc(f.then)); code != ExitFailure || !strings.Contains(errOut, "no mirror on disk") {
		t.Errorf("refs-at of an ID without a mirror: exit %d, stderr %q", code, errOut)
	}
	for _, bad := range []string{"~0", "~-1", "~07", "~x", "~"} {
		if code, _, errOut := f.run("refs-at", bad, rfc(f.then)); code != ExitFailure || !strings.Contains(errOut, "unknown repository") {
			t.Errorf("refs-at %s: exit %d, stderr %q", bad, code, errOut)
		}
	}
	if after := tree(t, f.dir); after != before {
		t.Fatalf("the read commands changed the data directory:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}
