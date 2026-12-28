package lfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

var ctx = context.Background()

func object(content string) state.LFSObject {
	oid, _ := fakeupstream.Pointer([]byte(content))
	return state.LFSObject{OID: oid, Size: int64(len(content))}
}

func newDir(t *testing.T) (*Dir, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "lfs")
	d := NewDir(root)
	if err := d.Prepare(); err != nil {
		t.Fatal(err)
	}
	return d, root
}

func leftovers(t *testing.T, root string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestDir(t *testing.T) {
	d, root := newDir(t)
	o := object("content")
	staged, err := d.Stage(ctx, o, strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Size(ctx, o.OID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a staged object is there before its commit: %v", err)
	}
	if err := staged.Commit(); err != nil {
		t.Fatal(err)
	}
	staged.Discard()
	if n, err := d.Size(ctx, o.OID); err != nil || n != o.Size {
		t.Fatalf("Size = %d, %v", n, err)
	}
	f, err := d.Open(ctx, o.OID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	if cerr := f.Close(); err != nil || cerr != nil || string(got) != "content" {
		t.Fatalf("read %q, %v, %v", got, err, cerr)
	}

	// Files that are not objects are not listed and not touched.
	stray := filepath.Join(root, "objects", "README")
	misplaced := filepath.Join(root, "objects", object("misplaced").OID)
	for _, path := range []string{stray, misplaced} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var listed []state.LFSObject
	if err := d.Each(ctx, func(o state.LFSObject) error { listed = append(listed, o); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0] != o {
		t.Errorf("listed %+v", listed)
	}
	for range 2 {
		if err := d.Delete(ctx, o.OID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Open(ctx, o.OID); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("after the removal: %v", err)
	}
}

func TestDirRefusesWhatIsNotTheObject(t *testing.T) {
	d, root := newDir(t)
	o := object("content")
	for name, content := range map[string]string{"too short": "cont", "too long": "content and more", "another": "CONTENT"} {
		if _, err := d.Stage(ctx, o, strings.NewReader(content)); !errors.Is(err, errContent) {
			t.Errorf("%s: %v", name, err)
		}
	}
	broken := errors.New("connection reset")
	if _, err := d.Stage(ctx, o, io.MultiReader(strings.NewReader("con"), errReader{broken})); !errors.Is(err, broken) {
		t.Errorf("a broken transfer: %v", err)
	}
	if n := leftovers(t, root); n != 0 {
		t.Errorf("%d files left in tmp", n)
	}
	// An object ID never becomes a path unchecked, whoever passes it.
	const bad = "../../../../etc/passwd"
	_, stageErr := d.Stage(ctx, state.LFSObject{OID: bad, Size: 1}, strings.NewReader("x"))
	_, openErr := d.Open(ctx, bad)
	_, sizeErr := d.Size(ctx, bad)
	for name, err := range map[string]error{"Stage": stageErr, "Open": openErr, "Size": sizeErr, "Delete": d.Delete(ctx, bad)} {
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s with a path for an OID: %v", name, err)
		}
	}
}

func TestDirClean(t *testing.T) {
	d, root := newDir(t)
	if _, err := d.Stage(ctx, object("content"), strings.NewReader("content")); err != nil {
		t.Fatal(err)
	}
	if n := leftovers(t, root); n != 1 {
		t.Fatalf("%d files in tmp", n)
	}
	// The directory was somebody's before: what they have in its tmp stays.
	foreign := filepath.Join(root, "tmp", "session")
	if err := os.MkdirAll(filepath.Join(root, "tmp", staging+"dir"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreign, []byte("not ours"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.Clean(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Errorf("a file that is not ghmirror's: %v", err)
	}
	if n := leftovers(t, root); n != 2 {
		t.Errorf("%d entries in tmp, want the two that are not ghmirror's", n)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
