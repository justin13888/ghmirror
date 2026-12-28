package web

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/state"
)

// The summary and the status page say which LFS objects are there, and why
// others are not; without any, or with LFS off, they do not mention LFS.
func TestLFSOnPages(t *testing.T) {
	e := newEnv(t, Options{LFS: true})
	pages := []string{"/Acme/Widget", "/-/status"}
	for _, page := range pages {
		if w := e.get(page); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "LFS") {
			t.Errorf("%s without LFS objects: %d, or it mentions LFS", page, w.Code)
		}
	}
	ctx := context.Background()
	var objects []state.LFSObject
	for i, c := range []string{"a", "b", "c", "d"} {
		objects = append(objects, state.LFSObject{OID: strings.Repeat(c, 64), Size: 2048 << i})
	}
	if err := e.State.RecordLFSScan(ctx, 1, state.LFSRepo{}, objects, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.State.RecordLFSStored(ctx, objects[0], e.Clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.State.SetLFSProblem(ctx, 1, state.LFSBudget, objects[1:2]); err != nil {
		t.Fatal(err)
	}
	if err := e.State.RecordLFSFailure(ctx, 1, objects[2], "HTTP 502 <bad>", e.Clock.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	wantPage(t, "summary", e.get(pages[0]), http.StatusOK, "Git LFS objects stored: 1 (2.0 KiB)",
		"missing: 1 waiting to be fetched", "missing: 1 waiting for space below the limit on all objects",
		"missing: 1 not delivered by GitHub", "Last Git LFS error: HTTP 502 &lt;bad&gt;")
	wantPage(t, "status", e.get(pages[1]), http.StatusOK, "stored (2.0 KiB)", "waiting to be fetched", "HTTP 502 &lt;bad&gt;")
	for _, p := range state.LFSProblems() {
		if lfsReasons[p] == "" {
			t.Errorf("no words for %q", p)
		}
	}

	// Turned off, nothing is served and nothing waits to be fetched.
	e.h = e.handler(Options{})
	for _, page := range pages {
		if w := e.get(page); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "LFS") {
			t.Errorf("%s with LFS off: %d, or it mentions LFS", page, w.Code)
		}
	}
}
