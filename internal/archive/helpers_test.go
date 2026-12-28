package archive

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/github"
	"github.com/justin13888/ghmirror/internal/obs"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
	"github.com/justin13888/ghmirror/internal/testing/fixture"
)

var (
	ctx   = context.Background()
	every = []state.ArchiveKind{state.ArchiveIssue, state.ArchivePull, state.ArchiveRelease}
	// long is well before the tests start.
	long = fixture.T0.Add(-48 * time.Hour)
)

type env struct {
	*fixture.Env
	t    *testing.T
	gh   *fakegithub.Server
	dir  *Dir
	logs strings.Builder
	full atomic.Bool
	// onRoom runs once, just before something is stored.
	onRoom func()
	a      *Archive
}

// newEnv has the repository acme/app (ID 1), of which the kinds are read.
func newEnv(t *testing.T, kinds ...state.ArchiveKind) *env {
	t.Helper()
	t.Parallel()
	e := &env{Env: fixture.New(t), t: t}
	e.Add(1, "acme/app")
	e.gh = fakegithub.New(t, e.Clock)
	e.gh.AddInstallation(1, "acme")
	e.gh.AddRepo(1, fakegithub.Repo{ID: 1, FullName: "acme/app"})
	e.dir = NewDir(e.Layout.Archive, e.Layout.Tmp)
	log := obs.NewLogger(&e.logs, slog.LevelDebug)
	client, err := github.New(github.Options{
		AppID: fakegithub.AppID, Key: e.gh.Key(), APIURL: e.gh.URL, GitURL: "https://git.example",
		HTTP: &http.Client{Timeout: 10 * time.Second}, Clock: e.Clock, Logger: log, Metrics: e.Metrics,
	})
	e.must(err)
	e.a, err = New(Options{
		State: e.State, Dir: e.dir, GitHub: client, Kinds: kinds, Room: e.room,
		Clock: e.Clock, Logger: log, Metrics: e.Metrics,
	})
	e.must(err)
	return e
}

func (e *env) room(uint64) bool {
	if f := e.onRoom; f != nil {
		e.onRoom = nil
		f()
	}
	return !e.full.Load()
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// sync reads what is due after so much time.
func (e *env) sync(after time.Duration) error {
	e.t.Helper()
	e.Clock.Advance(after)
	return e.a.Sync(ctx, 1, github.RepoRef{Installation: 1, FullName: "acme/app"})
}

func (e *env) item(kind state.ArchiveKind, number int64) state.ArchiveItem {
	e.t.Helper()
	item, err := e.State.ArchiveItem(ctx, 1, kind, number)
	e.must(err)
	return item
}

// version asserts which version of an item is current, and returns it.
func (e *env) version(kind state.ArchiveKind, number int64, want int) *Document {
	e.t.Helper()
	if got := e.item(kind, number).Version; got != want {
		e.t.Fatalf("%s %d is at version %d, want %d\n%s", kind, number, got, want, e.logs.String())
	}
	doc, err := e.dir.Read(1, kind, number, want)
	e.must(err)
	return doc
}

func (e *env) syncOf(kind state.ArchiveKind) state.ArchiveSync {
	e.t.Helper()
	all, err := e.State.ArchiveSyncs(ctx, 1)
	e.must(err)
	for _, s := range all {
		if s.Kind == kind {
			return s
		}
	}
	return state.ArchiveSync{}
}

func (e *env) assets() map[int64]state.ArchiveAsset {
	e.t.Helper()
	out, err := e.State.ArchiveAssets(ctx, 1)
	e.must(err)
	return out
}

func (e *env) content(asset int64) string {
	e.t.Helper()
	raw, err := os.ReadFile(e.dir.asset(1, asset))
	if os.IsNotExist(err) {
		return ""
	}
	e.must(err)
	return string(raw)
}

func (e *env) files() []string {
	e.t.Helper()
	var out []string
	e.must(filepath.WalkDir(e.Layout.Root, func(p string, d os.DirEntry, err error) error {
		rel, _ := filepath.Rel(e.Layout.Root, p)
		if err == nil && !d.IsDir() && (strings.HasPrefix(rel, "archive") || strings.HasPrefix(rel, ".ghmirror/tmp")) {
			out = append(out, rel)
		}
		return err
	}))
	return out
}

func said(id int64, body string, at time.Time) fakegithub.Said {
	return fakegithub.Said{ID: id, Author: "ada", Body: body, At: at}
}

// fill gives the repository one of each kind.
func (e *env) fill() (issue, pull fakegithub.Thread, release fakegithub.Release) {
	issue = fakegithub.Thread{
		Number: 1, Title: "It breaks", Body: "Steps", Author: "ada", UpdatedAt: long, Labels: []string{"bug"},
		Comments: []fakegithub.Said{said(11, "Me too", long)},
	}
	pull = fakegithub.Thread{
		Number: 2, Pull: true, Title: "Fix it", Author: "bob", State: "closed", Merged: true, UpdatedAt: long,
		Comments:       []fakegithub.Said{said(21, "Thanks", long)},
		Reviews:        []fakegithub.Said{{ID: 22, Author: "ada", Body: "Good", State: "APPROVED", At: long}},
		ReviewComments: []fakegithub.Said{{ID: 23, Author: "ada", Body: "Why?", Path: "main.go", At: long}},
	}
	release = fakegithub.Release{ID: 5, Tag: "v1", Name: "One", Body: "Notes", PublishedAt: long, Assets: []fakegithub.Asset{
		{ID: 51, Name: "app.zip", Content: []byte("zipped")}, {ID: 52, Name: "sums.txt", Content: []byte("sums")},
	}}
	e.gh.SetThread(1, issue)
	e.gh.SetThread(1, pull)
	e.gh.SetRelease(1, release)
	return issue, pull, release
}
