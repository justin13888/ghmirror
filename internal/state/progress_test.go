package state

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func get(t *testing.T, s *Store, id int64) Repo {
	t.Helper()
	r, err := s.GetRepo(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSyncBookkeeping(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "acme/app")

	// Failures accumulate and carry the next attempt.
	next := t0.Add(2 * time.Minute)
	n, err := s.RecordFailure(ctx, 1, t0, "fetch failed", next)
	if err != nil || n != 1 {
		t.Fatalf("first failure: %d, %v", n, err)
	}
	n, err = s.RecordFailure(ctx, 1, t0.Add(time.Minute), "fetch failed again", next.Add(time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("second failure: %d, %v", n, err)
	}
	r := get(t, s, 1)
	if r.Status != StatusFailing || r.FailCount != 2 || r.LastError != "fetch failed again" ||
		!r.LastSyncAt.Equal(t0.Add(time.Minute)) || !r.NextAttemptAt.Equal(next.Add(time.Hour)) || !r.LastSuccessAt.IsZero() {
		t.Fatalf("after failures: %+v", r)
	}

	// Success clears all of it.
	done := t0.Add(3 * time.Hour)
	if err := s.RecordSuccess(ctx, 1, done, 123456); err != nil {
		t.Fatal(err)
	}
	r = get(t, s, 1)
	if r.Status != StatusOK || r.FailCount != 0 || r.LastError != "" || !r.NextAttemptAt.IsZero() ||
		!r.LastSyncAt.Equal(done) || !r.LastSuccessAt.Equal(done) || r.SizeBytes != 123456 {
		t.Fatalf("after success: %+v", r)
	}

	// A long error is truncated, on a character boundary.
	long := strings.Repeat("é", maxErrorLen)
	if _, err := s.RecordFailure(ctx, 1, t0, long, time.Time{}); err != nil {
		t.Fatal(err)
	}
	r = get(t, s, 1)
	if len(r.LastError) > maxErrorLen+3 || !strings.HasSuffix(r.LastError, "...") || strings.ContainsRune(r.LastError, '�') {
		t.Fatalf("stored error has %d bytes, ends %q", len(r.LastError), r.LastError[len(r.LastError)-6:])
	}
	if !r.NextAttemptAt.IsZero() {
		t.Fatalf("zero next attempt stored as %v", r.NextAttemptAt)
	}

	if err := s.SetSize(ctx, 1, 99); err != nil {
		t.Fatal(err)
	}
	if err := s.SetNextAttempt(ctx, 1, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r = get(t, s, 1); r.SizeBytes != 99 || !r.NextAttemptAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("after SetSize/SetNextAttempt: %+v", r)
	}
}

// A sync that finishes after the repository was orphaned or suspended must
// not resurrect it.
func TestSyncResultDoesNotOverrideLifecycle(t *testing.T) {
	s, _ := open(t)
	for id, st := range map[int64]Status{1: StatusOrphaned, 2: StatusSuspended, 3: StatusSkipped, 4: StatusExpired} {
		add(t, s, id, "acme/r"+string(rune('0'+id)))
		if err := s.SetStatus(ctx, id, st, t0); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordSuccess(ctx, id, t0, 1); err != nil {
			t.Fatal(err)
		}
		if got := get(t, s, id).Status; got != st {
			t.Errorf("RecordSuccess turned %s into %s", st, got)
		}
		if _, err := s.RecordFailure(ctx, id, t0, "x", t0); err != nil {
			t.Fatal(err)
		}
		if got := get(t, s, id).Status; got != st {
			t.Errorf("RecordFailure turned %s into %s", st, got)
		}
	}
}

func TestStatusTransitions(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "acme/app")
	if _, err := s.RecordFailure(ctx, 1, t0, "x", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Orphaning starts the retention clock once.
	if err := s.SetStatus(ctx, 1, StatusOrphaned, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(ctx, 1, StatusOrphaned, t0.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r := get(t, s, 1); r.Status != StatusOrphaned || !r.OrphanedAt.Equal(t0) {
		t.Fatalf("orphaned row = %+v", r)
	}
	// Orphaned -> skipped keeps the clock running from the first moment.
	if err := s.SetStatus(ctx, 1, StatusSkipped, t0.Add(72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r := get(t, s, 1); r.Status != StatusSkipped || !r.OrphanedAt.Equal(t0) {
		t.Fatalf("skipped row = %+v", r)
	}

	// Coming back stops the clock and forgets the old backoff.
	if _, err := s.IncrementMissing(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(ctx, 1, StatusPending, t0); err != nil {
		t.Fatal(err)
	}
	if r := get(t, s, 1); r.Status != StatusPending || !r.OrphanedAt.IsZero() || r.MissingCount != 0 ||
		r.FailCount != 0 || !r.NextAttemptAt.IsZero() {
		t.Fatalf("revived row = %+v", r)
	}

	// Between syncable statuses the backoff is kept.
	if _, err := s.RecordFailure(ctx, 1, t0, "x", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(ctx, 1, StatusFailing, t0); err != nil {
		t.Fatal(err)
	}
	if r := get(t, s, 1); r.FailCount != 1 || !r.NextAttemptAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("backoff lost on a syncable transition: %+v", r)
	}

	if err := s.SetStatus(ctx, 1, StatusSuspended, t0); err != nil {
		t.Fatal(err)
	}
	if r := get(t, s, 1); r.Status != StatusSuspended || !r.OrphanedAt.IsZero() {
		t.Fatalf("suspended row = %+v", r)
	}

	if err := s.SetSize(ctx, 1, 500); err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(ctx, 1, StatusExpired, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r := get(t, s, 1); r.Status != StatusExpired || r.SizeBytes != 0 || !r.OrphanedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("expired row = %+v", r)
	}

	if err := s.SetStatus(ctx, 1, Status("gone"), t0); err == nil {
		t.Error("SetStatus accepted an unknown status")
	}
}

func TestMissingCount(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "acme/app")
	for want := 1; want <= 3; want++ {
		if n, err := s.IncrementMissing(ctx, 1); err != nil || n != want {
			t.Fatalf("IncrementMissing = %d, %v; want %d", n, err, want)
		}
	}
	if err := s.ResetMissing(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if r := get(t, s, 1); r.MissingCount != 0 {
		t.Fatalf("missing count after reset = %d", r.MissingCount)
	}
}

func TestMissingRepositoryIsNotFound(t *testing.T) {
	s, _ := open(t)
	errs := map[string]error{
		"SetStatus":        s.SetStatus(ctx, 9, StatusOK, t0),
		"SetStatusOrphan":  s.SetStatus(ctx, 9, StatusOrphaned, t0),
		"RecordSuccess":    s.RecordSuccess(ctx, 9, t0, 1),
		"RecordFailure":    second2(s.RecordFailure(ctx, 9, t0, "x", t0)),
		"SetNextAttempt":   s.SetNextAttempt(ctx, 9, t0),
		"SetSize":          s.SetSize(ctx, 9, 1),
		"IncrementMissing": second2(s.IncrementMissing(ctx, 9)),
		"ResetMissing":     s.ResetMissing(ctx, 9),
	}
	for name, err := range errs {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s on a missing repository: %v", name, err)
		}
	}
	if got, err := s.Names(ctx, 9); err != nil || len(got) != 0 {
		t.Errorf("Names of a missing repository = %v, %v", got, err)
	}
}

func TestDueRepos(t *testing.T) {
	s, _ := open(t)
	now := t0.Add(time.Hour)
	add(t, s, 1, "acme/never-synced")
	add(t, s, 2, "acme/synced-long-ago")
	add(t, s, 3, "acme/synced-recently")
	add(t, s, 4, "acme/backing-off")
	add(t, s, 5, "acme/backoff-over")
	add(t, s, 6, "acme/orphaned")
	add(t, s, 7, "acme/suspended")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.RecordSuccess(ctx, 2, t0.Add(-time.Hour), 1))
	must(s.RecordSuccess(ctx, 3, t0, 1))
	_, err := s.RecordFailure(ctx, 4, t0, "x", now.Add(time.Minute))
	must(err)
	_, err = s.RecordFailure(ctx, 5, t0.Add(time.Minute), "x", now)
	must(err)
	must(s.SetStatus(ctx, 6, StatusOrphaned, t0))
	must(s.SetStatus(ctx, 7, StatusSuspended, t0))

	due, err := s.DueRepos(ctx, now)
	must(err)
	if got := names(due); got != "acme/never-synced acme/synced-long-ago acme/synced-recently acme/backoff-over" {
		t.Fatalf("due = %q", got)
	}
}

func TestExpiredOrphans(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "acme/old-orphan")
	add(t, s, 2, "acme/young-orphan")
	add(t, s, 3, "acme/old-skipped")
	add(t, s, 4, "acme/live")
	add(t, s, 5, "acme/already-expired")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.SetStatus(ctx, 1, StatusOrphaned, t0))
	must(s.SetStatus(ctx, 2, StatusOrphaned, t0.Add(300*24*time.Hour)))
	must(s.SetStatus(ctx, 3, StatusSkipped, t0))
	must(s.SetStatus(ctx, 5, StatusOrphaned, t0))
	must(s.SetStatus(ctx, 5, StatusExpired, t0.Add(time.Hour)))

	got, err := s.ExpiredOrphans(ctx, t0.Add(24*time.Hour))
	must(err)
	if names(got) != "acme/old-orphan acme/old-skipped" {
		t.Fatalf("expired orphans = %q", names(got))
	}
}
