package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/justin13888/ghmirror/internal/archive"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fixture"
)

// seedArchive gives Acme/Widget issue 1, pull request 2 and release 5 with
// asset 51, every one with the secret in it.
func (e *env) seedArchive() {
	e.t.Helper()
	ctx := context.Background()
	must := func(err error) {
		e.t.Helper()
		if err != nil {
			e.t.Fatal(err)
		}
	}
	store := func(name string, content []byte) {
		path := filepath.Join(e.Layout.Archive, "1", name)
		must(os.MkdirAll(filepath.Dir(path), 0o750))
		must(os.WriteFile(path, content, 0o600))
	}
	at := fixture.T0
	for _, d := range []archive.Document{
		{Kind: state.ArchiveIssue, Thread: &archive.Thread{Number: 1, Title: secret, Body: secret}},
		{Kind: state.ArchivePull, Thread: &archive.Thread{Number: 2, Title: secret, Body: secret, Pull: &archive.Pull{}}},
		{Kind: state.ArchiveRelease, Release: &archive.Release{ID: 5, Name: secret, Body: secret, Assets: []archive.Asset{{ID: 51, Name: secret}}}},
	} {
		number := int64(5)
		if d.Thread != nil {
			number = d.Thread.Number
		}
		d.Format, d.RepoID, d.FetchedAt = archive.Format, 1, at
		raw, err := json.Marshal(d)
		must(err)
		store(fmt.Sprintf("%s/%d/1.json", d.Kind, number), raw)
		must(e.State.PutArchiveItem(ctx, 1, state.ArchiveItem{
			Kind: d.Kind, Number: number, Title: secret, State: "open", Version: 1, CreatedAt: at, UpdatedAt: at, ActivityAt: at, FetchedAt: at,
		}, int64(len(raw))))
		must(e.State.RecordArchiveSync(ctx, 1, state.ArchiveSync{Kind: d.Kind, AttemptedAt: at, SyncedAt: at}))
	}
	store("assets/51", []byte(secret+" in a file"))
	must(e.State.PutArchiveAsset(ctx, 1, state.ArchiveAsset{ID: 51, ReleaseID: 5, Name: secret, Size: 10, StoredAt: at}))
}

// What is archived is served behind sign-in alone, and cannot be changed.
func TestAcceptance_ArchivePages(t *testing.T) {
	e := newEnv(t)
	b := e.signIn()
	for _, p := range []string{"issues", "issues/1", "pulls", "pulls/2", "releases", "releases/5", "asset/51"} {
		target := "/Acme/Widget/-/" + p
		if got := e.raw(http.MethodGet, target, nil); got.Status == http.StatusOK || strings.Contains(got.Body, secret) {
			t.Errorf("%s without a session: %d", target, got.Status)
		}
		if got := b.get(target); got.Status != http.StatusOK || !strings.Contains(got.Body, secret) {
			t.Errorf("%s with a session: %d", target, got.Status)
		}
		if got := b.post(target, nil); got.Status != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d", target, got.Status)
		}
	}
	got := b.get("/Acme/Widget/-/asset/51")
	if got.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(got.Header.Get("Content-Disposition"), "attachment") {
		t.Errorf("asset: %v", got.Header)
	}
}
