package state

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func lfsObject(c string, size int64) LFSObject {
	return LFSObject{OID: strings.Repeat(c, 64), Size: size}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func missingOIDs(t *testing.T, s *Store, id int64) []LFSObject {
	t.Helper()
	refs, err := s.MissingLFS(ctx, id)
	must(t, err)
	var out []LFSObject
	for _, r := range refs {
		out = append(out, r.LFSObject)
	}
	return out
}

func TestLFSScan(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "a/b")
	if r, err := s.LFSRepo(ctx, 1); err != nil || r.Tips != nil {
		t.Fatalf("before any search: %+v, %v", r, err)
	}
	a, b, c := lfsObject("a", 3), lfsObject("b", 2), lfsObject("c", 1)
	must(t, s.RecordLFSScan(ctx, 1, LFSRepo{}, nil, true))
	if r, err := s.LFSRepo(ctx, 1); err != nil || r.Tips == nil || len(r.Tips) != 0 {
		t.Fatalf("a search that found no tips is not remembered: %+v, %v", r, err)
	}
	must(t, s.RecordLFSScan(ctx, 1, LFSRepo{Tips: []string{"t1", "t2"}, OldestArchive: 7}, []LFSObject{a, b}, false))
	must(t, s.RecordLFSScan(ctx, 1, LFSRepo{Tips: []string{"t3"}, OldestArchive: 8}, []LFSObject{b, c}, false))
	if r, err := s.LFSRepo(ctx, 1); err != nil || !slices.Equal(r.Tips, []string{"t3"}) || r.OldestArchive != 8 {
		t.Fatalf("after the search: %+v, %v", r, err)
	}
	if got := missingOIDs(t, s, 1); !slices.Equal(got, []LFSObject{c, b, a}) {
		t.Fatalf("missing, smallest first: %+v", got)
	}
	// A search of everything replaces, and keeps what is known of the rest.
	must(t, s.RecordLFSFailure(ctx, 1, b, "no", t0))
	must(t, s.RecordLFSScan(ctx, 1, LFSRepo{Tips: []string{"t3"}}, []LFSObject{b}, true))
	refs, err := s.MissingLFS(ctx, 1)
	must(t, err)
	if len(refs) != 1 || refs[0].LFSObject != b || refs[0].FailCount != 1 || refs[0].LastError != "no" || !refs[0].NextAttemptAt.Equal(t0) {
		t.Fatalf("after a full search: %+v", refs)
	}
	if ids, err := s.LFSRepoIDs(ctx); err != nil || !slices.Equal(ids, []int64{1}) {
		t.Fatalf("repositories: %v, %v", ids, err)
	}
	must(t, s.ForgetLFSRepo(ctx, 1))
	if got := missingOIDs(t, s, 1); len(got) != 0 {
		t.Fatalf("after forgetting it: %+v", got)
	}
	if err := s.RecordLFSScan(ctx, 99, LFSRepo{}, nil, true); err == nil {
		t.Error("recorded a search of an unknown repository")
	}
}

func TestLFSStored(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "a/one")
	add(t, s, 2, "a/two")
	a, b := lfsObject("a", 10), lfsObject("b", 20)
	wrong := LFSObject{OID: a.OID, Size: 11}
	must(t, s.RecordLFSScan(ctx, 1, LFSRepo{}, []LFSObject{a, b, wrong}, true))
	must(t, s.RecordLFSScan(ctx, 2, LFSRepo{}, []LFSObject{a}, true))
	for i, want := range []bool{true, false} {
		if added, err := s.RecordLFSStored(ctx, a, t0); err != nil || added != want {
			t.Fatalf("time %d: added = %v, %v", i, added, err)
		}
	}
	if got := missingOIDs(t, s, 1); !slices.Equal(got, []LFSObject{wrong, b}) {
		t.Fatalf("missing: %+v", got)
	}
	for _, tc := range []struct {
		id                 int64
		oid                string
		size               int64
		referenced, stored bool
	}{{1, a.OID, 10, true, true}, {1, b.OID, 20, true, false}, {2, b.OID, 0, false, false}, {2, a.OID, 10, true, true}} {
		size, referenced, stored, err := s.LFSReference(ctx, tc.id, tc.oid)
		if err != nil || size != tc.size || referenced != tc.referenced || stored != tc.stored {
			t.Errorf("LFSReference(%d, %.4s) = %d %v %v %v", tc.id, tc.oid, size, referenced, stored, err)
		}
	}
	if got, err := s.LFSObjects(ctx); err != nil || !reflect.DeepEqual(got, map[string]int64{a.OID: 10}) {
		t.Fatalf("stored: %v, %v", got, err)
	}
	for oid, want := range map[string]bool{a.OID: true, lfsObject("f", 1).OID: false} {
		if got, err := s.LFSReferenced(ctx, oid); err != nil || got != want {
			t.Errorf("LFSReferenced(%.4s) = %v, %v", oid, got, err)
		}
	}
	must(t, s.ForgetLFSObject(ctx, a.OID))
	if got := missingOIDs(t, s, 2); !slices.Equal(got, []LFSObject{a}) {
		t.Fatalf("missing after its loss: %+v", got)
	}
}

func TestLFSSummary(t *testing.T) {
	s, _ := open(t)
	add(t, s, 1, "a/one")
	add(t, s, 2, "a/two")
	if sum, err := s.LFSTotals(ctx); err != nil || sum.Any() {
		t.Fatalf("with nothing: %+v, %v", sum, err)
	}
	a, b, c, d := lfsObject("a", 10), lfsObject("b", 20), lfsObject("c", 30), lfsObject("d", 40)
	must(t, s.RecordLFSScan(ctx, 1, LFSRepo{}, []LFSObject{a, b, c}, true))
	must(t, s.RecordLFSScan(ctx, 2, LFSRepo{}, []LFSObject{a, d}, true))
	_, err := s.RecordLFSStored(ctx, a, t0)
	must(t, err)
	must(t, s.SetLFSProblem(ctx, 1, LFSBudget, []LFSObject{b}))
	must(t, s.SetLFSProblem(ctx, 1, LFSBudget, nil))
	must(t, s.RecordLFSFailure(ctx, 1, c, "gone "+strings.Repeat("x", 2*maxErrorLen), t0))
	one, err := s.LFSOfRepo(ctx, 1)
	must(t, err)
	if one.Objects != 1 || one.Bytes != 10 || one.MissingTotal() != 2 || one.Missing[LFSBudget] != 1 || one.Missing[LFSError] != 1 ||
		!strings.HasPrefix(one.LastError, "gone ") || len(one.LastError) > maxErrorLen+3 {
		t.Errorf("repository 1: %+v", one)
	}
	must(t, s.RecordLFSAttempt(ctx, 2, "the API is down", t0.Add(time.Hour)))
	must(t, s.RecordLFSAttempt(ctx, 2, "the API is down", t0.Add(time.Hour)))
	if r, err := s.LFSRepo(ctx, 2); err != nil || r.FailCount != 2 || r.LastError != "the API is down" || !r.NextAttemptAt.Equal(t0.Add(time.Hour)) {
		t.Errorf("after two failures: %+v, %v", r, err)
	}
	all, err := s.LFSTotals(ctx)
	must(t, err)
	if all.Objects != 1 || all.Bytes != 10 || all.MissingTotal() != 3 || all.Missing[LFSPending] != 1 || all.LastError != "the API is down" {
		t.Errorf("in total: %+v", all)
	}
	must(t, s.RecordLFSAttempt(ctx, 2, "", time.Time{}))
	if r, err := s.LFSRepo(ctx, 2); err != nil || r.FailCount != 0 || r.LastError != "" || !r.NextAttemptAt.IsZero() {
		t.Errorf("after a success: %+v, %v", r, err)
	}
}

func TestLFSClosedStore(t *testing.T) {
	s, _ := open(t)
	must(t, s.Close())
	_, repoErr := s.LFSRepo(ctx, 1)
	_, idsErr := s.LFSRepoIDs(ctx)
	_, missingErr := s.MissingLFS(ctx, 1)
	_, objectsErr := s.LFSObjects(ctx)
	_, referencedErr := s.LFSReferenced(ctx, "x")
	_, _, _, referenceErr := s.LFSReference(ctx, 1, "x")
	_, totalsErr := s.LFSTotals(ctx)
	for name, err := range map[string]error{
		"LFSRepo": repoErr, "LFSRepoIDs": idsErr, "MissingLFS": missingErr, "LFSObjects": objectsErr,
		"LFSReferenced": referencedErr, "LFSReference": referenceErr, "LFSTotals": totalsErr,
	} {
		if err == nil {
			t.Errorf("%s on a closed store succeeded", name)
		}
	}
}
