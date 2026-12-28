package state

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func measured(t *testing.T, s *Store, id int64, live, retained, other int64) {
	t.Helper()
	must(t, s.RecordUsage(ctx, id, RepoUsage{
		UsageBytes: UsageBytes{GitLive: live, GitRetained: retained, GitOther: other}, MeasuredAt: t0, Key: "k", Snapshots: 1,
	}, nil))
}

func store(t *testing.T, s *Store, id int64, objects ...LFSObject) {
	t.Helper()
	must(t, s.RecordLFSScan(ctx, id, LFSRepo{}, objects, false))
	for _, o := range objects {
		_, err := s.RecordLFSStored(ctx, o, t0)
		must(t, err)
	}
}

func TestRecordUsage(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "Acme/a")
	if _, ok, err := s.RepoUsage(ctx, 1); err != nil || ok {
		t.Fatalf("before a measurement: %v, %v", ok, err)
	}
	want := RepoUsage{
		UsageBytes: UsageBytes{GitLive: 100, GitRetained: 20, GitOther: 3}, MeasuredAt: t0, Key: "k", Snapshots: 7, Unattributed: true,
	}
	snaps := []SnapshotUsage{
		{TakenAt: t0, Git: 100, LFS: 5},
		{TakenAt: t0.Add(-time.Hour), Git: 90, GitOwn: 20, LFS: 4, LFSOwn: 1, ArchivedAt: t0},
		{TakenAt: t0.Add(-2 * time.Hour), Expired: true},
	}
	must(t, s.RecordUsage(ctx, 1, want, append(snaps, SnapshotUsage{TakenAt: t0.Add(-9 * time.Hour)})))
	must(t, s.RecordUsage(ctx, 1, want, snaps)) // replaces
	if got, ok, err := s.RepoUsage(ctx, 1); err != nil || !ok || got != want {
		t.Errorf("usage = %+v, %v, %v; want %+v", got, ok, err, want)
	}
	if got, err := s.SnapshotUsages(ctx, 1, 0, 10); err != nil || !reflect.DeepEqual(got, snaps) {
		t.Errorf("snapshots = %+v, %v; want %+v", got, err, snaps)
	}
	if got, err := s.SnapshotUsages(ctx, 1, 1, 1); err != nil || !reflect.DeepEqual(got, snaps[1:2]) {
		t.Errorf("second page = %+v, %v", got, err)
	}
	must(t, s.ForgetUsage(ctx, 1))
	if _, ok, err := s.RepoUsage(ctx, 1); err != nil || ok {
		t.Errorf("after forgetting it: %v, %v", ok, err)
	}
	if got, err := s.SnapshotUsages(ctx, 1, 0, 10); err != nil || len(got) != 0 {
		t.Errorf("snapshots after forgetting it: %v, %v", got, err)
	}
}

// A stored LFS object counts once in every total, whoever references it.
func TestSummariseUsage(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "Acme/a")
	add(t, s, 2, "acme/b")
	add(t, s, 3, "other/c")
	waiting := add(t, s, 4, "other/unmeasured")
	add(t, s, 5, "other/pending")
	must(t, s.RecordSuccess(ctx, waiting.ID, t0, 10))
	measured(t, s, 1, 1000, 200, 30)
	measured(t, s, 2, 500, 0, 5)
	measured(t, s, 3, 4000, 0, 0)

	everywhere, inAcme, only := lfsObject("a", 10000), lfsObject("b", 700), lfsObject("c", 40)
	store(t, s, 1, everywhere, inAcme, only)
	store(t, s, 2, everywhere, inAcme)
	store(t, s, 3, everywhere)
	must(t, s.RecordLFSScan(ctx, 3, LFSRepo{}, []LFSObject{lfsObject("d", 9)}, false)) // not stored
	must(t, s.SetLFSRetained(ctx, 1, []string{inAcme.OID, only.OID}))
	must(t, s.SetLFSRetained(ctx, 1, []string{everywhere.OID, inAcme.OID})) // replaces
	must(t, s.SetLFSRetained(ctx, 2, []string{inAcme.OID}))

	total, err := s.SummariseUsage(ctx, t0, true)
	must(t, err)
	if want := (UsageBytes{GitLive: 5500, GitRetained: 200, GitOther: 35, LFS: 10740, LFSRetained: 700}); total != want {
		t.Errorf("total = %+v, want %+v", total, want)
	}
	if total.Git() != 5735 || total.Total() != 16475 {
		t.Errorf("sums: %d, %d", total.Git(), total.Total())
	}
	orgs, err := s.UsageByOrg(ctx)
	must(t, err)
	if want := []OrgUsage{
		{Org: "other", Repos: 1, UsageBytes: UsageBytes{GitLive: 4000, LFS: 10000}},
		{Org: "acme", Repos: 2, UsageBytes: UsageBytes{GitLive: 1500, GitRetained: 200, GitOther: 35, LFS: 10740, LFSRetained: 700}},
	}; !reflect.DeepEqual(orgs, want) {
		t.Errorf("organisations = %+v\nwant %+v", orgs, want)
	}
	u, _, err := s.RepoUsage(ctx, 1)
	must(t, err)
	if u.LFS != 10740 || u.LFSShared != 10700 || u.LFSRetained != 10700 {
		t.Errorf("repository 1: %+v", u)
	}
	objects, err := s.StoredLFSOfRepo(ctx, 1)
	must(t, err)
	if want := (map[string]StoredLFS{everywhere.OID: {10000, true}, inAcme.OID: {700, true}, only.OID: {40, false}}); !reflect.DeepEqual(objects, want) {
		t.Errorf("stored objects = %+v", objects)
	}

	repos, err := s.MeasuredRepos(ctx, "", 0, 10)
	must(t, err)
	if len(repos) != 3 || repos[0].ID != 3 || repos[1].ID != 1 || repos[1].FullName != "Acme/a" || repos[2].ID != 2 {
		t.Errorf("repositories by size: %+v", repos)
	}
	if repos, err = s.MeasuredRepos(ctx, "ACME", 1, 1); err != nil || len(repos) != 1 || repos[0].ID != 2 {
		t.Errorf("second repository of acme: %+v, %v", repos, err)
	}
	for org, want := range map[string][2]int{"": {3, 1}, "Other": {1, 1}, "acme": {2, 0}, "none": {0, 0}} {
		if m, w, err := s.CountMeasured(ctx, org); err != nil || m != want[0] || w != want[1] {
			t.Errorf("%q: %d measured, %d waiting, %v; want %v", org, m, w, err, want)
		}
	}
	if name, err := s.OrgName(ctx, "OTHER"); err != nil || name != "other" {
		t.Errorf("name of an organisation: %q, %v", name, err)
	}
	if _, err := s.OrgName(ctx, "none"); !errors.Is(err, ErrNotFound) {
		t.Errorf("name of an unknown organisation: %v", err)
	}
}

// There is one sample a day, the last one of that day.
func TestUsageSamples(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "acme/a")
	summariseOn := func(at time.Time, trusted bool) {
		t.Helper()
		_, err := s.SummariseUsage(ctx, at, trusted)
		must(t, err)
	}
	summarise := func(at time.Time) { t.Helper(); summariseOn(at, true) }
	day := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	measured(t, s, 1, 100, 0, 0)
	summarise(day.Add(time.Hour))
	measured(t, s, 1, 200, 0, 0)
	summarise(day.Add(23 * time.Hour))
	measured(t, s, 1, 300, 0, 0)
	summarise(day.Add(24 * time.Hour))
	history := func(what string, get func() ([]UsageSample, error), want ...UsageSample) {
		t.Helper()
		if got, err := get(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %+v, %v; want %+v", what, got, err, want)
		}
	}
	first := UsageSample{Day: day, Repos: 1, UsageBytes: UsageBytes{GitLive: 200}}
	second := UsageSample{Day: day.AddDate(0, 0, 1), Repos: 1, UsageBytes: UsageBytes{GitLive: 300}}
	history("the mirror", func() ([]UsageSample, error) { return s.UsageHistory(ctx) }, first, second)
	history("the organisation", func() ([]UsageSample, error) { return s.OrgUsageHistory(ctx, "Acme") }, first, second)
	history("the repository", func() ([]UsageSample, error) { return s.RepoUsageHistory(ctx, 1) }, first, second)

	// What is gone has no figures today, and keeps those of days gone by.
	must(t, s.ForgetUsage(ctx, 1))
	summarise(day.Add(25 * time.Hour))
	if orgs, err := s.UsageByOrg(ctx); err != nil || len(orgs) != 0 {
		t.Errorf("organisations when nothing is left: %+v, %v", orgs, err)
	}
	history("the organisation, gone", func() ([]UsageSample, error) { return s.OrgUsageHistory(ctx, "acme") }, first)

	// On a clock nobody vouches for nothing is deleted, by age or as of a
	// later day.
	last, before := day.AddDate(0, 0, UsageSampleDays), day.AddDate(-50, 0, 0)
	summariseOn(last, false)
	summariseOn(before, false)
	history("samples of an uncertain clock", func() ([]UsageSample, error) { return s.UsageHistory(ctx) },
		UsageSample{Day: before}, first, UsageSample{Day: second.Day}, UsageSample{Day: last})
	summarise(last)
	history("old samples", func() ([]UsageSample, error) { return s.UsageHistory(ctx) },
		UsageSample{Day: second.Day}, UsageSample{Day: last})
}

func TestStorage(t *testing.T) {
	s, _ := open(t)
	if _, ok, err := s.Storage(ctx); ok || err != nil {
		t.Fatalf("before the first: %v, %v", ok, err)
	}
	want := Storage{Retention: 48 * time.Hour, LFS: true, LFSMaxTotal: 7, Volumes: []StorageVolume{{Git: true, Free: 1, Total: 2, MinFree: 3}}}
	must(t, s.SetStorage(ctx, want))
	if got, ok, err := s.Storage(ctx); err != nil || !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("storage = %+v, %v, %v", got, ok, err)
	}
	must(t, s.SetMeta(ctx, metaStorage, "nonsense"))
	if _, _, err := s.Storage(ctx); err == nil {
		t.Error("read nonsense")
	}
}
