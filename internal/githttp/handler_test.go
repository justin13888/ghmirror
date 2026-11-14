package githttp

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// lsRefs is a protocol v2 ls-refs request for the branches.
func lsRefs() []byte {
	return []byte(pktLine("command=ls-refs\n") + pktLine("object-format=sha1\n") + "0001" +
		pktLine("ref-prefix refs/heads/\n") + "0000")
}

func gz(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestUploadPackRequestBodies(t *testing.T) {
	e := newEnv(t, Options{MaxRequestBody: 256})
	url := e.url("Acme/Widget.git/git-upload-pack")
	v2 := map[string]string{"Git-Protocol": "version=2"}
	ctx := context.Background()

	resp, body := postAll(ctx, t, url, lsRefs(), v2)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "refs/heads/main") {
		t.Fatalf("plain ls-refs: %d %q", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != contentTypeResult {
		t.Errorf("Content-Type = %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		t.Errorf("Cache-Control = %q", cc)
	}

	zipped := map[string]string{"Git-Protocol": "version=2", "Content-Encoding": "gzip"}
	resp, body = postAll(ctx, t, url, gz(t, lsRefs()), zipped)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, "refs/heads/feature/x") {
		t.Fatalf("gzip ls-refs: %d %q", resp.StatusCode, body)
	}

	// An invalid Git-Protocol value is dropped, not forwarded: the child
	// speaks v0 and rejects the v2 command instead of obeying the header.
	_, body = postAll(ctx, t, url, lsRefs(), map[string]string{"Git-Protocol": "version=2:evil=1"})
	if strings.Contains(body, "refs/heads/main") {
		t.Fatalf("a malformed Git-Protocol header was honoured: %q", body)
	}

	for name, tc := range map[string]struct {
		body   []byte
		header map[string]string
		want   int
	}{
		"over the cap":     {bytes.Repeat([]byte("0000"), 200), v2, http.StatusRequestEntityTooLarge},
		"inflates too far": {gz(t, make([]byte, 1<<16)), zipped, http.StatusRequestEntityTooLarge},
		"not gzip":         {[]byte("plainly not gzip"), zipped, http.StatusBadRequest},
		"other encoding":   {lsRefs(), map[string]string{"Content-Encoding": "br"}, http.StatusUnsupportedMediaType},
		"wrong type":       {lsRefs(), map[string]string{"Content-Type": "text/plain"}, http.StatusUnsupportedMediaType},
		"garbage":          {[]byte("zzzz"), v2, http.StatusInternalServerError},
	} {
		resp, body := postAll(ctx, t, url, tc.body, tc.header)
		if resp.StatusCode != tc.want {
			t.Errorf("%s: status %d, want %d (%q)", name, resp.StatusCode, tc.want, body)
		}
		// Whatever went wrong, the client is told the status and nothing
		// else: not what git printed, not where the repository lives.
		if body != http.StatusText(tc.want)+"\n" || strings.Contains(body, e.Layout.Root) {
			t.Errorf("%s: error body %q", name, body)
		}
	}
}

// postAll posts a whole body and reads the whole answer.
func postAll(ctx context.Context, t *testing.T, url string, body []byte, header map[string]string) (answer, string) {
	t.Helper()
	resp := post(ctx, t, url, bytes.NewReader(body), header)
	defer func() { _ = resp.Body.Close() }()
	return answer{StatusCode: resp.StatusCode, Header: resp.Header}, readAll(t, resp)
}

// answer is the part of a response that outlives its body.
type answer struct {
	StatusCode int
	Header     http.Header
}

func do(t *testing.T, method, url string, header map[string]string) (answer, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return answer{StatusCode: resp.StatusCode, Header: resp.Header}, readAll(t, resp)
}

func TestInfoRefs(t *testing.T) {
	e := newEnv(t, Options{})
	url := e.url("Acme/Widget.git/info/refs?service=git-upload-pack")

	resp, body := do(t, http.MethodGet, url, nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != contentTypeAdvertisement {
		t.Fatalf("v0 advertisement: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.HasPrefix(body, "001e# service=git-upload-pack\n0000") || !strings.Contains(body, "refs/heads/main") {
		t.Errorf("v0 advertisement body: %q", body)
	}
	if resp.Header.Get("Pragma") != "no-cache" || resp.Header.Get("Expires") == "" {
		t.Errorf("advertisement is cacheable: %v", resp.Header)
	}

	resp, body = do(t, http.MethodGet, url, map[string]string{"Git-Protocol": "version=2"})
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(body, "000eversion 2\n") {
		t.Errorf("v2 advertisement: %d %q", resp.StatusCode, body)
	}

	for name, tc := range map[string]struct {
		method, path string
		want         int
	}{
		"unknown repository":  {http.MethodGet, "acme/nope.git/info/refs?service=git-upload-pack", http.StatusNotFound},
		"invalid reference":   {http.MethodGet, "acme/widget~0.git/info/refs?service=git-upload-pack", http.StatusNotFound},
		"post to info/refs":   {http.MethodPost, "acme/widget.git/info/refs?service=git-upload-pack", http.StatusMethodNotAllowed},
		"get on the rpc":      {http.MethodGet, "acme/widget.git/git-upload-pack", http.StatusMethodNotAllowed},
		"not a git path":      {http.MethodGet, "acme/widget", http.StatusNotFound},
		"rpc on unknown repo": {http.MethodPost, "acme/nope/git-upload-pack", http.StatusNotFound},
	} {
		if resp, body := do(t, tc.method, e.url(tc.path), nil); resp.StatusCode != tc.want {
			t.Errorf("%s: status %d, want %d (%q)", name, resp.StatusCode, tc.want, body)
		}
	}

	// A repository that is known but was never cloned is not there yet
	// (TestNeverSyncedRepositoryIsNotServed has the rest).
	e.Add(2, "acme/pending")
	resp, _ = do(t, http.MethodGet, e.url("acme/pending.git/info/refs?service=git-upload-pack"), nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("never-cloned repository: status %d", resp.StatusCode)
	}
}

// Everything but upload-pack gets the same 403, whatever the repository.
func TestForbiddenServices(t *testing.T) {
	e := newEnv(t, Options{})
	for _, path := range forbiddenPaths {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			resp, body := do(t, method, e.url(path), nil)
			if resp.StatusCode != http.StatusForbidden || body != ForbiddenBody {
				t.Errorf("%s %s: %d %q", method, path, resp.StatusCode, body)
			}
		}
	}
	if n := testutil.ToFloat64(e.Metrics.UploadPack.WithLabelValues("forbidden")); int(n) != 2*len(forbiddenPaths) {
		t.Errorf("forbidden counter = %v", n)
	}
}

// With every slot taken the next request is turned away at once, and the
// slot is free again when the first request ends.
func TestConcurrencyLimit(t *testing.T) {
	git, release := fakeGit(t)
	e := newEnv(t, Options{MaxConcurrent: 1, Git: git})
	url := e.url("Acme/Widget.git/git-upload-pack")
	first := post(context.Background(), t, url, strings.NewReader("0000"), nil)
	defer func() { _ = first.Body.Close() }()
	started := make([]byte, len("started\n"))
	if _, err := io.ReadFull(first.Body, started); err != nil || string(started) != "started\n" {
		t.Fatalf("first request: %q, %v", started, err)
	}
	if n := testutil.ToFloat64(e.Metrics.UploadPackInFlight); n != 1 {
		t.Errorf("in flight = %v, want 1", n)
	}

	second, body := postAll(context.Background(), t, url, []byte("0000"), nil)
	if second.StatusCode != http.StatusServiceUnavailable || second.Header.Get("Retry-After") == "" {
		t.Fatalf("second request: %d %q %v", second.StatusCode, body, second.Header)
	}
	if n := testutil.ToFloat64(e.Metrics.UploadPack.WithLabelValues("busy")); n != 1 {
		t.Errorf("busy counter = %v", n)
	}

	release()
	readAll(t, first)
	go release()
	third, body := postAll(context.Background(), t, url, []byte("0000"), nil)
	if third.StatusCode != http.StatusOK || body != "started\n" {
		t.Fatalf("third request: %d %q", third.StatusCode, body)
	}
}

// A client that goes away takes its git child with it.
func TestClientDisconnectKillsChild(t *testing.T) {
	git, _ := fakeGit(t)
	e := newEnv(t, Options{Git: git})
	done := make(chan struct{})
	e.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		e.h.ServeHTTP(w, r)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp := post(ctx, t, e.url("Acme/Widget.git/git-upload-pack"), strings.NewReader("0000"), nil)
	defer func() { _ = resp.Body.Close() }()
	started := make([]byte, len("started\n"))
	if _, err := io.ReadFull(resp.Body, started); err != nil {
		t.Fatal(err)
	}
	cancel() // the child is still working
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the handler is still running after the client disconnected")
	}
	if n := testutil.ToFloat64(e.Metrics.UploadPackInFlight); n != 0 {
		t.Errorf("in flight = %v after the disconnect", n)
	}
	if n := testutil.ToFloat64(e.Metrics.UploadPack.WithLabelValues("canceled")); n != 1 {
		t.Errorf("canceled counter = %v", n)
	}
}

// The number of slots is exported, so that an alert on "every slot in use"
// compares with what this process actually allows.
func TestSlotCapacityIsExported(t *testing.T) {
	e := newEnv(t, Options{})
	if got := testutil.ToFloat64(e.Metrics.UploadPackSlots); got != 16 || DefaultMaxConcurrent != 16 {
		t.Errorf("ghmirror_upload_pack_slots = %v by default, want %d (docs/spec/07-http.md says 16)", got, DefaultMaxConcurrent)
	}
}

func TestConfiguredSlotCapacityIsExported(t *testing.T) {
	e := newEnv(t, Options{MaxConcurrent: 3})
	if got := testutil.ToFloat64(e.Metrics.UploadPackSlots); got != 3 {
		t.Errorf("ghmirror_upload_pack_slots = %v with 3 slots", got)
	}
}

func TestNewRequiresOptions(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("New accepted empty options")
	}
}
