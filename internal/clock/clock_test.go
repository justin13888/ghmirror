package clock

import (
	"testing"
	"time"
)

func TestSystemClock(t *testing.T) {
	var c Clock = System{}
	before := time.Now()
	got := c.Now()
	if got.Before(before) || got.After(time.Now()) {
		t.Fatalf("System.Now() = %v, outside [%v, now]", got, before)
	}
}

func TestFakeClock(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	f := NewFake(start)
	var c Clock = f
	if !c.Now().Equal(start) {
		t.Fatalf("Now = %v", c.Now())
	}
	if got := f.Advance(90 * time.Second); !got.Equal(start.Add(90*time.Second)) || !f.Now().Equal(got) {
		t.Fatalf("Advance = %v, Now = %v", got, f.Now())
	}
	f.Set(start.Add(-time.Hour)) // clocks do step backwards
	if !f.Now().Equal(start.Add(-time.Hour)) {
		t.Fatalf("Set did not move the clock: %v", f.Now())
	}
}
