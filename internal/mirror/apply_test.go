package mirror

import (
	"context"
	"testing"
	"time"
)

// Every apply batch checks the old value of each ref it touches. If a ref
// changed between planning and applying, the batch is rejected as a whole
// and the unexpected value survives, to be handled by the next sync.
func TestApplyRejectsRefsThatChangedSincePlanning(t *testing.T) {
	tests := []struct {
		name string
		// at is the crash point just before the batch under test.
		at  Step
		ref string
	}{
		{"delete batch", StepArchived, "refs/heads/gone"},
		{"update batch", StepDeleted, "refs/heads/topic"},
		{"create in update batch", StepDeleted, "refs/heads/fresh"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			u := e.up.Create("concurrent")
			u.Commit("main", "one")
			u.Commit("topic", "topic")
			u.Commit("gone", "gone")
			intruder := u.Commit("elsewhere", "a commit nobody planned for")
			r := e.repo(1)
			e.sync(r, u)
			prev := e.live(r).Refs

			u.DeleteRef("refs/heads/gone")
			u.ForcePush("topic", "topic rewritten") // so its old tip is archived first
			u.Commit("fresh", "fresh")

			// Between plan and batch, the ref moves under our feet.
			r.hook = func(s Step) error {
				if s == tt.at {
					e.mustRun(r, "update-ref", tt.ref, intruder)
				}
				return nil
			}
			e.clock.Advance(time.Minute)
			_, err := r.Sync(ctx, u.URL(), e.creds)
			r.hook = nil
			if err == nil {
				t.Fatalf("the %s went through although %s had changed", tt.name, tt.ref)
			}
			if got := e.live(r).Refs[tt.ref]; got != intruder {
				t.Fatalf("%s = %q after the rejected batch, want the concurrent value %s", tt.ref, got, intruder)
			}
			e.assertNothingLost(r, prev)

			// The next sync plans from what is there now. The concurrent
			// value is not upstream's, so it is archived, not dropped.
			e.sync(r, u)
			e.assertMirrors(r, u)
			e.assertNothingLost(r, prev)
			e.assertLogComplete(r)
			e.archiveOf(r, tt.ref, intruder)
		})
	}
}
