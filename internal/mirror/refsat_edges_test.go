package mirror

import (
	"context"
	"errors"
	"io"
	"math"
	"testing"
	"time"
)

// Times git's own date parser would not take at face value: before 1970 it
// does not parse "@<negative>" and silently falls back to "now", which would
// answer with the newest snapshot; far in the future it overflows.
func TestRefsAtTimeEdges(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("edges")
	r := e.repo(1)
	ctx := context.Background()
	u.Commit("main", "one")
	e.sync(r, u)
	first := e.clock.Now()
	e.clock.Advance(time.Hour)
	u.Commit("main", "two")
	e.sync(r, u)
	second := e.clock.Now()

	for _, at := range []time.Time{
		time.Unix(-1, 0), time.Unix(-1, 999_999_999), time.Date(1969, 12, 31, 23, 59, 59, 0, time.UTC),
		time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC), {}, time.Unix(math.MinInt64/2, 0),
		time.Unix(0, 0), first.Add(-time.Nanosecond), first.Add(-time.Second),
	} {
		if _, snap, err := r.RefsAt(ctx, at); !errors.Is(err, ErrBeforeFirstSnapshot) {
			t.Errorf("RefsAt(%v) = snapshot at %v, %v; want ErrBeforeFirstSnapshot", at, snap.Time, err)
		}
		if err := r.Bundle(ctx, io.Discard, at); !errors.Is(err, ErrBeforeFirstSnapshot) {
			t.Errorf("Bundle(%v) = %v; want ErrBeforeFirstSnapshot", at, err)
		}
	}
	// A snapshot dated after the real "now": a time git cannot parse must
	// not be read as "now" and miss it.
	e.clock.Set(time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC))
	u.Commit("main", "three")
	e.sync(r, u)
	third := e.clock.Now()

	for at, want := range map[time.Time]time.Time{
		first:                             first,
		first.Add(500 * time.Millisecond): first,
		second.Add(-time.Nanosecond):      first,
		second:                            second,
		second.Add(time.Nanosecond):       second,
		time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC): second,
		third.Add(-time.Second):                     second,
		third:                                       third,
		time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC):    third,
		time.Date(292277026596, 1, 1, 0, 0, 0, 0, time.UTC): third,
		time.Unix(math.MaxInt64, 0):                         third,
	} {
		_, snap, err := r.RefsAt(ctx, at)
		if err != nil || !snap.Time.Equal(want) {
			t.Errorf("RefsAt(%v) = snapshot at %v, %v; want the one at %v", at, snap.Time, err, want)
		}
	}
}
