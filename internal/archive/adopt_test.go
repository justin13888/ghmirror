package archive

import (
	"database/sql"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/state"
)

// An adoption that is cut short leaves no item with a part of its versions,
// and the next one makes up for all of it.
func TestAdoptCutShort(t *testing.T) {
	e := newEnv(t, every...)
	issue, _, _ := e.fill()
	e.must(e.sync(0))
	issue.Body, issue.UpdatedAt = "Edited", e.Clock.Now()
	e.gh.SetThread(1, issue)
	e.must(e.sync(time.Hour))
	before, err := e.State.ArchiveVersions(ctx, 1, state.ArchiveIssue, 1)
	e.must(err)
	e.must(e.State.ForgetArchive(ctx, 1))

	db, err := sql.Open("sqlite", e.Layout.StateDB)
	e.must(err)
	defer func() { _ = db.Close() }()
	interrupt := func(when string) {
		t.Helper()
		_, err := db.ExecContext(ctx, `CREATE TRIGGER cut BEFORE INSERT ON `+when+` BEGIN SELECT RAISE(ABORT, 'cut short'); END`)
		e.must(err)
		if err := e.a.adopt(ctx, 1); err == nil {
			t.Fatal("the adoption was not cut short")
		}
		_, err = db.ExecContext(ctx, `DROP TRIGGER cut`)
		e.must(err)
	}
	interrupt(`archive_versions WHEN NEW.version = 2`)
	interrupt(`archive_assets`)
	e.must(e.a.adopt(ctx, 1))
	after, err := e.State.ArchiveVersions(ctx, 1, state.ArchiveIssue, 1)
	e.must(err)
	if !slices.Equal(before, after) {
		t.Errorf("versions = %+v\nwant %+v", after, before)
	}
	if a := e.assets()[51]; a.ReleaseID != 5 || a.Name != "app.zip" {
		t.Errorf("asset = %+v", a)
	}
	if _, err := os.Stat(e.dir.version(1, state.ArchiveIssue, 1, 2)); err != nil {
		t.Error(err)
	}
}
