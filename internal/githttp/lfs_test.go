package githttp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/lfs"
	"github.com/justin13888/ghmirror/internal/state"
	"github.com/justin13888/ghmirror/internal/testing/fakeupstream"
)

// gatedStorage has one object, and hands it out only once released.
type gatedStorage struct {
	lfs.Storage
	content  string
	arrived  chan struct{}
	released chan struct{}
}

type gatedObject struct{ io.ReadSeeker }

func (gatedObject) Close() error { return nil }

func (g *gatedStorage) Open(ctx context.Context, _ string) (io.ReadSeekCloser, error) {
	g.arrived <- struct{}{}
	select {
	case <-g.released:
		return gatedObject{strings.NewReader(g.content)}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// 64 downloads run at once. The next one is told to come back, and gets the
// object once there is room.
func TestLFSDownloadsAreBounded(t *testing.T) {
	const limit = 64 // docs/spec/07-http.md
	e := newEnv(t, Options{})
	storage := &gatedStorage{content: "model", arrived: make(chan struct{}, limit+2), released: make(chan struct{})}
	e.h.lfs = lfs.NewReader(e.State, storage)
	oid, _ := fakeupstream.Pointer([]byte(storage.content))
	o := state.LFSObject{OID: oid, Size: int64(len(storage.content))}
	ctx := context.Background()
	if err := e.State.RecordLFSScan(ctx, 1, state.LFSRepo{}, []state.LFSObject{o}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.State.RecordLFSStored(ctx, o, e.Clock.Now()); err != nil {
		t.Fatal(err)
	}

	type answer struct {
		status int
		header http.Header
		body   string
		err    error
	}
	get := func() (a answer) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.url("Acme/Widget.git/info/lfs/objects/"+oid), nil)
		if err != nil {
			return answer{err: err}
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return answer{err: err}
		}
		defer func() { _ = resp.Body.Close() }()
		var body bytes.Buffer
		_, err = body.ReadFrom(resp.Body)
		return answer{resp.StatusCode, resp.Header, body.String(), err}
	}
	answers := make(chan answer, limit)
	for range limit {
		go func() { answers <- get() }()
	}
	for range limit {
		select {
		case <-storage.arrived:
		case a := <-answers:
			t.Fatalf("a download within the limit ended early: %d %q, %v", a.status, a.body, a.err)
		}
	}

	a := get()
	if a.err != nil || a.status != http.StatusServiceUnavailable || a.header.Get("Retry-After") == "" ||
		a.header.Get("Content-Type") != lfs.MediaType {
		t.Errorf("one download too many: %d %v %q, %v", a.status, a.header, a.body, a.err)
	}
	if n := testutil.ToFloat64(e.Metrics.LFSRequests.WithLabelValues(opDownload, "busy")); n != 1 {
		t.Errorf("%v downloads counted as turned away", n)
	}

	close(storage.released)
	for range limit {
		if a := <-answers; a.err != nil || a.status != http.StatusOK || a.body != storage.content {
			t.Errorf("a download within the limit: %d %q, %v", a.status, a.body, a.err)
		}
	}
	if a := get(); a.err != nil || a.status != http.StatusOK {
		t.Errorf("a download after the others: %d, %v", a.status, a.err)
	}
}
