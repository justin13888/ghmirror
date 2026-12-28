package state

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestArchive(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "acme/a")
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	put := func(kind ArchiveKind, number int64, version int, state string, hour int, bytes int64) {
		t.Helper()
		must(t, s.PutArchiveItem(ctx, 1, ArchiveItem{
			Kind: kind, Number: number, Title: "t", State: state, CreatedAt: at(-int(number)), UpdatedAt: at(hour), ActivityAt: at(hour),
			FetchedAt: at(hour), Version: version,
		}, bytes))
	}
	put(ArchiveIssue, 1, 1, "open", 0, 100)
	put(ArchiveIssue, 1, 2, "closed", 1, 120)
	put(ArchiveIssue, 1, 2, "closed", 2, 0) // the same version again
	put(ArchiveIssue, 2, 1, "open", 0, 10)
	put(ArchiveRelease, 1, 1, "published", 0, 5)
	put(ArchiveRelease, 2, 1, "published", 0, 5) // created earlier

	versions, err := s.ArchiveVersions(ctx, 1, ArchiveIssue, 1)
	must(t, err)
	if want := []ArchiveVersion{{2, at(1), time.Time{}, 120}, {1, at(0), at(1), 100}}; !slices.Equal(versions, want) {
		t.Errorf("versions = %v, want %v", versions, want)
	}
	numbers := func(kind ArchiveKind, state string, offset, limit int) (out []int64) {
		items, err := s.ArchiveItems(ctx, 1, kind, state, offset, limit)
		must(t, err)
		for _, i := range items {
			out = append(out, i.Number)
		}
		return out
	}
	if got := numbers(ArchiveIssue, "", 0, -1); !slices.Equal(got, []int64{2, 1}) {
		t.Errorf("issues = %v", got)
	}
	if got := numbers(ArchiveIssue, "closed", 0, 10); !slices.Equal(got, []int64{1}) {
		t.Errorf("closed issues = %v", got)
	}
	if got := numbers(ArchiveRelease, "", 0, 10); !slices.Equal(got, []int64{1, 2}) {
		t.Errorf("releases = %v", got)
	}
	if got := numbers(ArchiveIssue, "", 1, 1); !slices.Equal(got, []int64{1}) {
		t.Errorf("second page = %v", got)
	}

	must(t, s.PutArchiveAsset(ctx, 1, ArchiveAsset{ID: 7, ReleaseID: 1, Name: "a", Size: 1000, StoredAt: at(0)}))
	must(t, s.PutArchiveAsset(ctx, 1, ArchiveAsset{ID: 8, ReleaseID: 1, Name: "b", Size: 5000, LastError: "no"})) // not stored
	must(t, s.PutArchiveAsset(ctx, 1, ArchiveAsset{ID: 9, ReleaseID: 1, Name: "c", Size: 40, StoredAt: at(0), GoneAt: at(3)}))
	must(t, s.SetArchiveDeleted(ctx, 1, ArchiveIssue, 2, at(4)))
	must(t, s.SetArchiveDeleted(ctx, 1, ArchiveIssue, 2, at(9))) // known since
	if i, err := s.ArchiveItem(ctx, 1, ArchiveIssue, 2); err != nil || !i.DeletedAt.Equal(at(4)) {
		t.Errorf("deleted issue: %+v, %v", i, err)
	}

	// Live: issue 1 v2, both releases, asset 7. Retained: issue 1 v1, issue 2, asset 9.
	measured(t, s, 1, 1, 0, 0)
	total, err := s.SummariseUsage(ctx, t0, true)
	must(t, err)
	if total.Archive != 100+120+10+5+5+1000+40 || total.ArchiveRetained != 100+10+40 || total.Total() != total.Archive+1 {
		t.Errorf("usage = %+v", total)
	}
	if h, err := s.UsageHistory(ctx); err != nil || len(h) != 1 || h[0].UsageBytes != total {
		t.Errorf("sample = %+v, %v", h, err)
	}

	expired := func(hour int) []ArchiveRef {
		out, err := s.ExpiredArchive(ctx, at(hour))
		must(t, err)
		return out
	}
	if got := expired(1); len(got) != 0 {
		t.Errorf("expired too early: %v", got)
	}
	if want, got := []ArchiveRef{{1, ArchiveIssue, 1, 1, 100}, {1, "", 9, 0, 40}, {1, ArchiveIssue, 2, 1, 10}}, expired(5); len(got) != 3 ||
		!slices.Contains(got, want[0]) || !slices.Contains(got, want[1]) || !slices.Contains(got, want[2]) {
		t.Errorf("expired = %v, want %v", got, want)
	}
	for _, v := range expired(5) {
		must(t, s.ForgetArchived(ctx, v))
	}
	if _, err := s.ArchiveItem(ctx, 1, ArchiveIssue, 2); !errors.Is(err, ErrNotFound) {
		t.Errorf("an item without a version: %v", err)
	}
	if got := numbers(ArchiveIssue, "", 0, -1); !slices.Equal(got, []int64{1}) || len(expired(100)) != 0 {
		t.Errorf("left: %v", got)
	}

	sync := ArchiveSync{Kind: ArchivePull, AttemptedAt: at(1), LastError: "x"}
	must(t, s.RecordArchiveSync(ctx, 1, sync))
	sync.SyncedAt, sync.FullAt, sync.LastError = at(2), at(2), ""
	must(t, s.RecordArchiveSync(ctx, 1, sync))
	if got, err := s.ArchiveSyncs(ctx, 1); err != nil || !slices.Equal(got, []ArchiveSync{sync}) {
		t.Errorf("syncs = %v, %v", got, err)
	}
	must(t, s.ForgetArchive(ctx, 1))
	syncs, err := s.ArchiveSyncs(ctx, 1)
	must(t, err)
	assets, err := s.ArchiveAssets(ctx, 1)
	must(t, err)
	if len(syncs)+len(assets)+len(numbers(ArchiveRelease, "", 0, -1)) != 0 {
		t.Error("something is left of a forgotten archive")
	}
}

func TestArchiveClosedStore(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "acme/a")
	must(t, s.Close())
	for name, err := range map[string]error{
		"put item":  s.PutArchiveItem(ctx, 1, ArchiveItem{}, 0),
		"put asset": s.PutArchiveAsset(ctx, 1, ArchiveAsset{}),
		"deleted":   s.SetArchiveDeleted(ctx, 1, ArchiveIssue, 1, t0),
		"sync":      s.RecordArchiveSync(ctx, 1, ArchiveSync{}),
		"forget":    s.ForgetArchive(ctx, 1),
		"forgotten": s.ForgetArchived(ctx, ArchiveRef{}),
	} {
		if err == nil {
			t.Errorf("%s succeeded on a closed store", name)
		}
	}
	if _, err := s.ArchiveItem(ctx, 1, ArchiveIssue, 1); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("item: %v", err)
	}
}
