package mirror

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// staleFiles lists what a killed git can leave in the pack directory and
// next to refs.
func staleFiles(t *testing.T, r *Repo) []string {
	t.Helper()
	var found []string
	for _, pattern := range []string{"objects/pack/tmp_*", "objects/pack/*.keep", "refs/heads/*.lock", "*.lock"} {
		m, err := filepath.Glob(filepath.Join(r.Path(), pattern))
		if err != nil {
			t.Fatal(err)
		}
		found = append(found, m...)
	}
	return found
}

// waitFor polls until cond holds. It waits on another process (git), which
// no clock can be injected into.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRecoverSweepsEveryKindOfStaleFile(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("sweep")
	u.Commit("main", "one")
	r := e.repo(1)
	e.sync(r, u)
	e.mustRun(r, "pack-refs", "--all")

	oid := e.live(r).Refs["refs/heads/main"]
	stale := []string{
		"HEAD.lock", "packed-refs.lock", "config.lock",
		"refs/heads/main.lock", "refs/ghmirror/incoming/heads/main.lock",
		"objects/pack/tmp_pack_AbCdEf", "objects/pack/tmp_idx_AbCdEf", "objects/pack/.tmp-123-pack-abc.pack",
		"objects/pack/pack-0000000000000000000000000000000000000000.keep",
		"objects/pack/multi-pack-index.lock",
		"objects/" + oid[:2] + "/tmp_obj_AbCdEf",
		"objects/tmp_objdir-incoming-AbCdEf/pack/tmp_pack_x",
	}
	for _, rel := range stale {
		path := filepath.Join(r.Path(), rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, err := r.Recover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Locks != 7 || res.Tmp != 5 {
		t.Errorf("removed %d locks and %d tmp, want 7 and 5", res.Locks, res.Tmp)
	}
	for _, rel := range stale {
		if _, err := os.Stat(filepath.Join(r.Path(), rel)); !os.IsNotExist(err) {
			t.Errorf("%s survives recovery", rel)
		}
	}
	// Real data is untouched.
	e.fsck(r)
	u.Commit("main", "two")
	e.sync(r, u)
	e.assertMirrors(r, u)
}

func TestStoreSweepsTemporaryRepositories(t *testing.T) {
	e := newEnv(t)
	e.repo(1)
	tmp := filepath.Join(e.data, "repos", "7.git.tmp")
	if err := os.MkdirAll(filepath.Join(tmp, "objects"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecoverAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatalf("leftover %s survives startup recovery", tmp)
	}
	ids, err := e.store.IDs()
	if err != nil || len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("IDs = %v, %v", ids, err)
	}
	if _, err := e.store.Open(7); !errors.Is(err, ErrNotExist) {
		t.Fatalf("Open(7) = %v", err)
	}
}
