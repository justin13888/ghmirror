package mirror

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// unreachable writes two objects no ref reaches, one loose and one in a
// pack, and returns their IDs. They stand for what maintenance may meet and
// must not judge: objects of a fetch that has no ref yet, objects whose
// last ref another step is about to write. Only the retention pass decides
// that an object is garbage.
func (e *env) unreachable(r *Repo, tag string) (loose, packed string) {
	e.t.Helper()
	write := func(content string) string {
		path := filepath.Join(e.t.TempDir(), "blob")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			e.t.Fatal(err)
		}
		return e.mustRun(r, "hash-object", "-w", path)
	}
	loosePath := func(oid string) string { return filepath.Join(r.dir, "objects", oid[:2], oid[2:]) }

	// Packed: reachable for the length of one repack, then not.
	packed = write("unreachable, packed: " + tag)
	e.mustRun(r, "update-ref", "refs/ghmirror-test/hold", packed)
	e.mustRun(r, "repack", "-d", "--quiet")
	e.mustRun(r, "update-ref", "-d", "refs/ghmirror-test/hold")
	if _, err := os.Stat(loosePath(packed)); err == nil {
		e.t.Fatalf("object %s is still loose: the test would not cover a packed one", packed)
	}
	loose = write("unreachable, loose: " + tag)
	if _, err := os.Stat(loosePath(loose)); err != nil {
		e.t.Fatalf("object %s is not loose: %v", loose, err)
	}
	for _, oid := range []string{loose, packed} {
		if !e.exists(r, oid) {
			e.t.Fatalf("object %s was not written", oid)
		}
		if strings.Contains(e.mustRun(r, "rev-list", "--objects", "--all"), oid) {
			e.t.Fatalf("object %s is reachable; the test does not prove anything", oid)
		}
	}
	return loose, packed
}

// Maintenance deletes nothing it cannot find elsewhere: an object no ref
// reaches, loose or packed, is still there after any number of runs.
func TestMaintainKeepsUnreachableObjects(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("unreachable")
	r := e.repo(1)
	ctx := context.Background()
	u.Commit("main", "base")
	e.sync(r, u)

	var objects []string
	for i := range 4 {
		loose, packed := e.unreachable(r, string(rune('a'+i)))
		objects = append(objects, loose, packed)
		u.Commit("main", "more") // new packs, so the geometric repack has work
		e.sync(r, u)
		if err := r.Maintain(ctx); err != nil {
			t.Fatal(err)
		}
		for _, oid := range objects {
			if !e.exists(r, oid) {
				t.Fatalf("round %d: maintenance removed the unreachable object %s", i, oid)
			}
		}
	}
	e.fsck(r)
	e.assertMirrors(r, u)
}

// The command set itself: exactly these, and nothing in it that can delete
// an object that is not stored elsewhere.
func TestMaintenanceCommandsCannotDeleteObjects(t *testing.T) {
	want := [][]string{
		{"repack", "-d", "--quiet", "--geometric=2", "--write-midx"},
		{"commit-graph", "write", "--reachable", "--split"},
		{"pack-refs", "--all"},
	}
	if !slices.EqualFunc(maintenanceCommands, want, slices.Equal[[]string]) {
		t.Errorf("maintenance runs %v, want %v; a change here needs a reason and this test changed with it", maintenanceCommands, want)
	}
	for _, cmd := range maintenanceCommands {
		switch cmd[0] {
		case "prune", "gc", "reflog", "prune-packed", "maintenance":
			t.Errorf("maintenance runs `git %s`, which deletes objects", strings.Join(cmd, " "))
		}
		for _, arg := range cmd[1:] {
			name, _, _ := strings.Cut(arg, "=")
			switch {
			case slices.Contains([]string{"--cruft", "--expire", "--expire-to", "--cruft-expiration", "--unpack-unreachable", "--prune", "--auto"}, name),
				// -a and -A, alone or bundled (-ad): repack everything
				// reachable and drop the old packs with what was not.
				!strings.HasPrefix(arg, "--") && strings.HasPrefix(arg, "-") && strings.ContainsAny(arg, "aA"):
				t.Errorf("`git %s`: %s can drop unreachable objects", strings.Join(cmd, " "), arg)
			}
		}
	}
}
