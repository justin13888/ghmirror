package mirror

import (
	"context"
	"testing"
)

// Reaches tells history that only moved forward from history that is lost,
// also while the objects of the lost part are still there.
func TestReaches(t *testing.T) {
	e := newEnv(t)
	u := e.up.Create("acme/a")
	first := u.Commit("main", "first")
	u.SetRef("refs/heads/side", first)
	side := u.Commit("side", "side")
	tip := u.Commit("main", "second")
	tag := u.AnnotatedTag("v1", first, "release")
	blob := u.GitInput([]byte("a key"), "hash-object", "-w", "--stdin")
	u.SetRef("refs/tags/key", blob)
	r := e.repo(1)
	if _, err := r.Sync(context.Background(), u.URL(), e.creds); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		tips, old []string
		want      bool
	}{
		"nothing is gone":         {[]string{tip}, nil, true},
		"moved forward":           {[]string{tip}, []string{first}, true},
		"tag on kept history":     {[]string{tip, tag}, []string{first}, true},
		"discarded":               {[]string{tip}, []string{first, side}, false},
		"everything is gone":      {nil, []string{first}, false},
		"a file with its own ref": {[]string{tip}, []string{blob}, false},
	} {
		if got, err := r.Reaches(context.Background(), tc.tips, tc.old); err != nil || got != tc.want {
			t.Errorf("%s: %v, %v; want %v", name, got, err, tc.want)
		}
	}
	missing := "1111111111111111111111111111111111111111"
	if _, err := r.Reaches(context.Background(), []string{tip}, []string{missing}); err == nil {
		t.Error("an object that is not there is no error")
	}
}
