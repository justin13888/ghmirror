//go:build unix

package sched

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// A repository that retention removes leaves the sums with the pass, also
// when nothing else is measured and the day has its sample already.
func TestRemovedRepositoryLeavesTheSums(t *testing.T) {
	e := newEnv(t, func(s *settings) { s.retention = 10 * day })
	e.gh.AddInstallation(1, "acme")
	e.add(1, 1, "acme/a")
	e.add(1, 2, "acme/b")
	e.clock.Advance(day / 2) // passes are at noon
	e.healthy()
	e.gh.RemoveRepo(2)
	for range OrphanAfter {
		e.cycle()
	}
	expires := e.row(2).OrphanedAt.Add(10 * day)
	e.clock.Set(expires.Add(-2 * poll)) // a pass a little too early
	e.healthy()
	midnight := expires.Truncate(day).Add(2 * day)
	e.clock.Set(midnight.Add(-23 * time.Hour))
	e.healthy()
	before, measured := e.total(), testutil.ToFloat64(e.metrics.StorageMeasurements.WithLabelValues("ok"))
	if !e.hasDir(2) || before.Repos != 2 {
		t.Fatalf("before the pass: on disk %v, %+v", e.hasDir(2), before)
	}
	e.clock.Set(midnight.Add(-time.Hour))
	e.healthy()
	after := e.total()
	if e.hasDir(2) || !after.Day.Equal(before.Day) || testutil.ToFloat64(e.metrics.StorageMeasurements.WithLabelValues("ok")) != measured {
		t.Fatalf("the pass: on disk %v, samples of %v and %v", e.hasDir(2), before.Day, after.Day)
	}
	left, _ := e.usage(1)
	if after.Repos != 1 || after.Git() != left.Git() {
		t.Errorf("after the pass: %+v, want just %+v", after, left)
	}
	if got := testutil.ToFloat64(e.metrics.StorageGit.WithLabelValues("live")); got != float64(left.GitLive) {
		t.Errorf("metric of live git bytes = %v, want %d", got, left.GitLive)
	}
}

// A pass that failed between deleting refs and freeing their objects is made
// good by the next one. No ref changes then, and the figures still follow.
func TestLateReclaimIsMeasured(t *testing.T) {
	e := newEnv(t, func(s *settings) { s.retention = 10 * day })
	e.gh.AddInstallation(1, "acme")
	a := e.add(1, 1, "acme/a")
	a.CommitContent("work", "big", noise(1, 100*kib))
	e.healthy()
	a.DeleteRef("refs/heads/work")
	e.healthy()

	refs, err := e.gitIn(1, "for-each-ref", "--format=%(refname)", "refs/ghmirror/archive")
	if err != nil || len(strings.Fields(refs)) != 1 {
		t.Fatalf("archive refs: %q, %v", refs, err)
	}
	if _, err := e.gitIn(1, "update-ref", "-d", strings.TrimSpace(refs)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.mirror(1).Path(), "ghmirror-reclaim-pending"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	e.s.usageStale(1)
	e.clock.Advance(usageInterval)
	e.healthy()
	if u, _ := e.usage(1); u.GitRetained != 0 || u.GitOther < 100*kib {
		t.Fatalf("with objects nothing reaches: %+v", u)
	}
	e.clock.Advance(day)
	e.healthy()
	u, _ := e.usage(1)
	size, err := e.mirror(1).Size()
	if err != nil || u.Git() != size || u.GitOther >= 100*kib {
		t.Errorf("after they were freed: %+v, on disk %d, %v", u, size, err)
	}
}

// Samples cannot be made again: like history they are deleted by age only
// when a discovery vouches for the clock.
func TestSamplesSurviveAWrongClock(t *testing.T) {
	e := newEnv(t)
	e.gh.AddInstallation(1, "acme")
	e.add(1, 1, "acme/a")
	for range 3 {
		e.healthy()
		e.clock.Advance(day)
	}
	e.healthy() // today's retention pass is done
	right := e.clock.Now()
	days := func() (out []string) {
		t.Helper()
		history, err := e.state.UsageHistory(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range history {
			out = append(out, s.Day.Format(time.DateOnly))
		}
		return out
	}
	const known = "2026-01-01 2026-01-02 2026-01-03 2026-01-04"
	e.gh.Inject(fakegithub.Fault{Status: 500, Times: -1})
	for _, wrong := range []time.Time{time.Unix(0, 0), right.Add((state.UsageSampleDays + 100) * day)} {
		e.clock.Set(wrong)
		e.cycle()
		if got := strings.Join(days(), " "); !strings.Contains(got, known) {
			t.Errorf("samples after a cycle at %s: %s", wrong.UTC().Format(time.DateOnly), got)
		}
	}
	// Right again but not known to be, and then known to be, on one day.
	e.clock.Set(right.Add(time.Hour))
	e.cycle()
	if got := days(); len(got) != 6 {
		t.Errorf("samples before GitHub answers: %v", got)
	}
	e.gh.ClearFaults()
	e.healthy()
	if got := strings.Join(days(), " "); got != known {
		t.Errorf("samples on the right clock: %s", got)
	}
}
