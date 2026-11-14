//go:build unix

package datadir

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func prepare(t *testing.T) Layout {
	t.Helper()
	l, err := Prepare(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestPrepareCreatesLayout(t *testing.T) {
	l := prepare(t)
	want := map[string]os.FileMode{
		l.Root:                             0o750,
		filepath.Join(l.Root, ".ghmirror"): 0o700,
		filepath.Join(l.Root, ".ghmirror", "tmp"):  0o700,
		filepath.Join(l.Root, ".ghmirror", "home"): 0o700,
		filepath.Join(l.Root, "repos"):             0o750,
	}
	for dir, mode := range want {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Errorf("%s: %v", dir, err)
			continue
		}
		// At most the intended mode: the umask may take bits away.
		if got := info.Mode().Perm(); got&^mode != 0 {
			t.Errorf("%s has mode %o, want at most %o", dir, got, mode)
		}
	}
	if l.StateDB != filepath.Join(l.Root, ".ghmirror", "state.db") ||
		l.LockFile != filepath.Join(l.Root, ".ghmirror", "lock") ||
		l.SessionKeyFile != filepath.Join(l.Root, ".ghmirror", "session.key") {
		t.Errorf("layout = %+v", l)
	}
	// Idempotent, and it keeps what is there.
	marker := filepath.Join(l.Repos, "1.git")
	if err := os.Mkdir(marker, 0o750); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(l.Root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("Prepare removed existing data: %v", err)
	}

	if _, err := Prepare("relative/data"); err == nil {
		t.Error("Prepare accepted a relative path")
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(file); err == nil {
		t.Error("Prepare accepted a file as the data directory")
	}
}

func TestSessionKey(t *testing.T) {
	l := prepare(t)
	key, err := l.SessionKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(key) != SessionKeySize || bytes.Equal(key, make([]byte, SessionKeySize)) {
		t.Fatalf("key = %x", key)
	}
	info, err := os.Stat(l.SessionKeyFile)
	if err != nil || info.Mode().Perm() != 0o600 || info.Size() != SessionKeySize {
		t.Fatalf("key file: %v, %v", info, err)
	}
	again, err := l.SessionKey()
	if err != nil || !bytes.Equal(again, key) {
		t.Fatal("the session key changed between calls")
	}
	entries, err := os.ReadDir(l.Internal)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "session.key" && e.Name() != "tmp" && e.Name() != "home" {
			t.Errorf("leftover %s in the internal directory", e.Name())
		}
	}

	other := prepare(t)
	otherKey, err := other.SessionKey()
	if err != nil || bytes.Equal(otherKey, key) {
		t.Fatal("two data directories got the same key")
	}

	// A damaged key is reported, never silently replaced.
	if err := os.WriteFile(l.SessionKeyFile, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.SessionKey(); err == nil {
		t.Fatal("accepted a truncated session key")
	}
	if data, _ := os.ReadFile(l.SessionKeyFile); string(data) != "short" {
		t.Fatal("a damaged key file was overwritten")
	}
}

// Processes starting together agree on one key.
func TestSessionKeyConcurrentCreation(t *testing.T) {
	l := prepare(t)
	keys := make([][]byte, 16)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Go(func() {
			k, err := l.SessionKey()
			if err != nil {
				t.Error(err)
			}
			keys[i] = k
		})
	}
	wg.Wait()
	for _, k := range keys {
		if !bytes.Equal(k, keys[0]) {
			t.Fatal("concurrent creators ended up with different keys")
		}
	}
}

func TestSessionKeyErrors(t *testing.T) {
	l := Paths(filepath.Join(t.TempDir(), "never-prepared"))
	if _, err := l.SessionKey(); err == nil {
		t.Error("created a session key in a directory that does not exist")
	}
	if err := l.CleanTmp(); err == nil {
		t.Error("CleanTmp succeeded without a tmp directory")
	}
	if _, err := l.Lock(); err == nil {
		t.Error("locked a data directory that does not exist")
	}
}

func TestCleanTmp(t *testing.T) {
	l := prepare(t)
	if err := os.MkdirAll(filepath.Join(l.Tmp, "dir", "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.Tmp, "bundle.tmp"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.CleanTmp(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(l.Tmp)
	if err != nil || len(entries) != 0 {
		t.Fatalf("tmp after cleaning: %v, %v", entries, err)
	}
}

func TestLockExcludesWithinProcess(t *testing.T) {
	l := prepare(t)
	first, err := l.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Lock(); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Lock = %v, want ErrLocked", err)
	}
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	second, err := l.Lock()
	if err != nil {
		t.Fatalf("Lock after Release: %v", err)
	}
	if err := second.Release(); err != nil {
		t.Fatal(err)
	}
	if err := second.Release(); err == nil {
		t.Error("double Release reported no error")
	}
}

// The lock outlives every reference to it: only Release or process exit
// ends it. Before the registry in datadir.go, the garbage collector closed
// the lock file of a dropped *Lock and the lock vanished.
func TestLockSurvivesGarbageCollection(t *testing.T) {
	l := prepare(t)
	func() {
		if _, err := l.Lock(); err != nil { // the *Lock is dropped right here
			t.Fatal(err)
		}
	}()
	for range 20 {
		runtime.GC()
		time.Sleep(5 * time.Millisecond) // let finalizers and cleanups run
		if k, err := l.Lock(); !errors.Is(err, ErrLocked) {
			if k != nil {
				_ = k.Release()
			}
			t.Fatalf("the lock was lost when its holder dropped the reference: %v", err)
		}
	}
}

func TestLockAccessors(t *testing.T) {
	l := prepare(t)
	k, err := l.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if !k.Held() || k.Layout() != l {
		t.Fatalf("Held = %v, Layout = %+v", k.Held(), k.Layout())
	}
	if err := k.Release(); err != nil {
		t.Fatal(err)
	}
	if k.Held() {
		t.Fatal("Held after Release")
	}
}
