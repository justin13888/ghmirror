package state_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/datadir"
	"github.com/justin13888/ghmirror/internal/state"
)

// A writable state store exists only with the held writer lock: none
// without a lock, none from a released one, and one that outlives its lock
// stops writing (docs/spec/06-state.md).
func TestOpenNeedsTheHeldWriterLock(t *testing.T) {
	ctx := context.Background()
	layout, err := datadir.Prepare(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if st, err := state.Open(ctx, nil); err == nil {
		_ = st.Close()
		t.Fatal("Open without a lock returned a store")
	}
	lock, err := layout.Lock()
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(ctx, lock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	if st.ReadOnly() {
		t.Fatal("the writer's store is read-only")
	}
	if _, _, err := st.UpsertRepo(ctx, state.Discovered{ID: 1, FullName: "acme/app"}, state.StatusPending, now); err != nil {
		t.Fatal(err)
	}

	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if !st.ReadOnly() {
		t.Error("the store is still writable after its lock was released")
	}
	if _, _, err := st.UpsertRepo(ctx, state.Discovered{ID: 2, FullName: "acme/lib"}, state.StatusPending, now); !errors.Is(err, state.ErrReadOnly) {
		t.Errorf("write after the lock was released: %v, want ErrReadOnly", err)
	}
	if err := st.SetMeta(ctx, "k", "v"); !errors.Is(err, state.ErrReadOnly) {
		t.Errorf("SetMeta after the lock was released: %v, want ErrReadOnly", err)
	}
	// Reading still works.
	if r, err := st.GetRepo(ctx, 1); err != nil || r.FullName != "acme/app" {
		t.Errorf("read after release = %+v, %v", r, err)
	}
	if again, err := state.Open(ctx, lock); err == nil {
		_ = again.Close()
		t.Error("Open with a released lock returned a store")
	}
}
