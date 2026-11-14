package state

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func names(repos []Repo) string {
	out := make([]string, len(repos))
	for i, r := range repos {
		out[i] = r.FullName
	}
	return strings.Join(out, " ")
}

func TestUpsertRepo(t *testing.T) {
	s, _ := open(t)
	d := Discovered{ID: 10, InstallationID: 5, FullName: "Acme/App", Private: true}
	r, created, err := s.UpsertRepo(ctx, d, StatusPending, t0)
	if err != nil || !created {
		t.Fatalf("first upsert: created=%v err=%v", created, err)
	}
	want := Repo{ID: 10, InstallationID: 5, FullName: "Acme/App", Status: StatusPending, Private: true}
	if r != want {
		t.Fatalf("row = %+v, want %+v", r, want)
	}

	// A later listing refreshes metadata but not status or sync history.
	if err := s.RecordSuccess(ctx, 10, t0, 4096); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IncrementMissing(ctx, 10); err != nil {
		t.Fatal(err)
	}
	d = Discovered{ID: 10, InstallationID: 6, FullName: "Acme/Renamed", Archived: true, Fork: true}
	r, created, err = s.UpsertRepo(ctx, d, StatusSkipped, t0.Add(time.Hour))
	if err != nil || created {
		t.Fatalf("second upsert: created=%v err=%v", created, err)
	}
	if r.Status != StatusOK || r.InstallationID != 6 || r.FullName != "Acme/Renamed" || r.Private ||
		!r.Archived || !r.Fork || r.MissingCount != 0 || r.SizeBytes != 4096 || !r.LastSuccessAt.Equal(t0) {
		t.Fatalf("row after refresh = %+v", r)
	}
	if got, err := s.Names(ctx, 10); err != nil || strings.Join(got, " ") != "acme/renamed acme/app" {
		t.Fatalf("names = %v, %v", got, err)
	}

	// A filtered repository starts skipped, with the retention clock running.
	sk, _, err := s.UpsertRepo(ctx, Discovered{ID: 11, InstallationID: 5, FullName: "acme/filtered"}, StatusSkipped, t0)
	if err != nil || sk.Status != StatusSkipped || !sk.OrphanedAt.Equal(t0) {
		t.Fatalf("skipped row = %+v, %v", sk, err)
	}

	for _, bad := range []Discovered{
		{ID: 0, FullName: "a/b"}, {ID: -1, FullName: "a/b"}, {ID: 1, FullName: "noslash"},
		{ID: 1, FullName: "a/b/c"}, {ID: 1, FullName: "/b"}, {ID: 1, FullName: "a/"},
		{ID: 1, FullName: "a/b~3"}, {ID: 1, FullName: "a /b"},
	} {
		if _, _, err := s.UpsertRepo(ctx, bad, StatusPending, t0); err == nil {
			t.Errorf("UpsertRepo accepted %+v", bad)
		}
	}
	if _, _, err := s.UpsertRepo(ctx, Discovered{ID: 1, FullName: "a/b"}, Status("bogus"), t0); err == nil {
		t.Error("UpsertRepo accepted an unknown status")
	}
}

func TestGetAndList(t *testing.T) {
	s, _ := open(t)
	if _, err := s.GetRepo(ctx, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRepo of nothing: %v", err)
	}
	add(t, s, 3, "zeta/tool")
	add(t, s, 1, "Acme/app")
	add(t, s, 2, "acme/Lib")
	if _, _, err := s.UpsertRepo(ctx, Discovered{ID: 4, InstallationID: 9, FullName: "other/app"}, StatusSkipped, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetStatus(ctx, 2, StatusOrphaned, t0); err != nil {
		t.Fatal(err)
	}

	list := func(f ListFilter) string {
		t.Helper()
		repos, err := s.ListRepos(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		return names(repos)
	}
	if got := list(ListFilter{}); got != "Acme/app acme/Lib other/app zeta/tool" {
		t.Errorf("all = %q", got)
	}
	if got := list(ListFilter{Query: "APP"}); got != "Acme/app other/app" {
		t.Errorf("query = %q", got)
	}
	if got := list(ListFilter{Query: "100%_"}); got != "" {
		t.Errorf("query with LIKE metacharacters matched %q", got)
	}
	if got := list(ListFilter{Statuses: []Status{StatusOrphaned, StatusSkipped}}); got != "acme/Lib other/app" {
		t.Errorf("by status = %q", got)
	}
	if got := list(ListFilter{InstallationID: 9}); got != "other/app" {
		t.Errorf("by installation = %q", got)
	}
	if got := list(ListFilter{Statuses: []Status{StatusPending}, Query: "acme"}); got != "Acme/app" {
		t.Errorf("combined = %q", got)
	}

	counts, err := s.CountByStatus(ctx)
	if err != nil || counts[StatusPending] != 2 || counts[StatusOrphaned] != 1 || counts[StatusSkipped] != 1 || len(counts) != 3 {
		t.Fatalf("counts = %v, %v", counts, err)
	}
}

func TestStatusHelpers(t *testing.T) {
	for _, st := range []Status{StatusPending, StatusOK, StatusFailing, StatusOrphaned, StatusSuspended, StatusSkipped, StatusExpired} {
		if !st.Valid() {
			t.Errorf("%s is not valid", st)
		}
		if got, want := st.Syncable(), st == StatusPending || st == StatusOK || st == StatusFailing; got != want {
			t.Errorf("%s.Syncable() = %v", st, got)
		}
	}
	if Status("").Valid() || Status("OK").Valid() {
		t.Error("an unknown status is valid")
	}
}

func TestResolve(t *testing.T) {
	s, _ := open(t)
	resolve := func(ref string) int64 {
		t.Helper()
		r, err := s.Resolve(ctx, ref)
		if errors.Is(err, ErrNotFound) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}

	add(t, s, 1, "Acme/App")
	if resolve("acme/app") != 1 || resolve("ACME/APP") != 1 || resolve("acme/app~1") != 1 {
		t.Fatal("a current name does not resolve")
	}
	if resolve("acme/app~2") != 0 || resolve("acme/other") != 0 {
		t.Fatal("something that does not exist resolves")
	}

	// Rename: the old name keeps resolving while nobody else holds it.
	if _, _, err := s.UpsertRepo(ctx, Discovered{ID: 1, InstallationID: 1, FullName: "Acme/Renamed"}, StatusPending, t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if resolve("acme/renamed") != 1 || resolve("acme/app") != 1 {
		t.Fatal("old or new name does not resolve after a rename")
	}

	// A new repository takes the old name: the current holder wins, and
	// the renamed one is still reachable through ~id.
	add(t, s, 2, "acme/app")
	if resolve("acme/app") != 2 || resolve("acme/app~1") != 1 || resolve("acme/app~2") != 2 || resolve("acme/renamed") != 1 {
		t.Fatal("name shadowing is wrong")
	}
	if resolve("acme/renamed~2") != 0 {
		t.Fatal("~id resolved a repository that never had that name")
	}

	// Two repositories hold the same current name (one orphaned, its
	// successor active): the active one wins.
	add(t, s, 3, "acme/tool")
	if err := s.SetStatus(ctx, 3, StatusOrphaned, t0); err != nil {
		t.Fatal(err)
	}
	add(t, s, 4, "acme/tool")
	add(t, s, 5, "acme/tool")
	if err := s.SetStatus(ctx, 5, StatusSuspended, t0); err != nil {
		t.Fatal(err)
	}
	if resolve("acme/tool") != 4 {
		t.Fatalf("active repository does not win its name: got %d", resolve("acme/tool"))
	}
	if err := s.SetStatus(ctx, 4, StatusSkipped, t0); err != nil {
		t.Fatal(err)
	}
	if resolve("acme/tool") != 5 {
		t.Fatalf("suspended should beat orphaned and skipped: got %d", resolve("acme/tool"))
	}

	// Expired repositories no longer hold names, but ~id still finds the row.
	if err := s.SetStatus(ctx, 2, StatusExpired, t0); err != nil {
		t.Fatal(err)
	}
	if resolve("acme/app") != 1 || resolve("acme/app~2") != 2 {
		t.Fatal("expired repository still shadows a name, or vanished from ~id")
	}

	for _, bad := range []string{"", "acme", "acme/app~", "acme/app~x", "acme/app~01", "acme/app~-1", "a/b/c", "acme/app~1~2", "../etc~1"} {
		if _, err := s.Resolve(ctx, bad); !errors.Is(err, ErrNotFound) {
			t.Errorf("Resolve(%q) = %v, want ErrNotFound", bad, err)
		}
	}
}

// The current holder of a name wins over a repository that merely used to
// have it, whatever their IDs and whenever each was last seen; and a rename
// really does give the old name up.
func TestResolvePrefersTheCurrentHolder(t *testing.T) {
	s, _ := open(t)
	upsert := func(id int64, name string, at time.Time) {
		t.Helper()
		if _, _, err := s.UpsertRepo(ctx, Discovered{ID: id, InstallationID: 1, FullName: name}, StatusPending, at); err != nil {
			t.Fatal(err)
		}
	}
	// Repository 9 had the name most recently and has the higher ID: every
	// tie-break other than "current" favours it.
	upsert(2, "acme/placeholder", t0)
	upsert(9, "acme/app", t0.Add(2*time.Hour))
	upsert(9, "acme/app-renamed", t0.Add(3*time.Hour))
	if r, err := s.Resolve(ctx, "acme/app"); err != nil || r.ID != 9 {
		t.Fatalf("old name while nobody else holds it = %+v, %v", r, err)
	}
	upsert(2, "acme/app", t0.Add(time.Hour)) // an older observation, a lower ID

	if r, err := s.Resolve(ctx, "acme/app"); err != nil || r.ID != 2 {
		t.Fatalf("Resolve(acme/app) = repository %d, %v; want 2, the current holder", r.ID, err)
	}
	if r, err := s.Resolve(ctx, "acme/app~9"); err != nil || r.ID != 9 {
		t.Fatalf("the former holder is unreachable through ~id: %+v, %v", r, err)
	}
	if r, err := s.Resolve(ctx, "acme/app-renamed"); err != nil || r.ID != 9 {
		t.Fatalf("new name = %+v, %v", r, err)
	}
	// The bookkeeping behind it: exactly one current name per repository.
	var current int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM repo_names WHERE repo_id = 9 AND current = 1`).Scan(&current); err != nil || current != 1 {
		t.Fatalf("repository 9 has %d current names, %v", current, err)
	}
	if got, err := s.Names(ctx, 9); err != nil || strings.Join(got, " ") != "acme/app-renamed acme/app" {
		t.Fatalf("names of 9 = %v, %v", got, err)
	}
}
