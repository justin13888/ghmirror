//go:build unix

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/testing/fakemanifest"
)

func TestAppManifestRefusesToOverwrite(t *testing.T) {
	for _, existing := range []string{AppIDFile, AppKeyFile} {
		m := &manifestRun{t: t, out: t.TempDir()}
		path := filepath.Join(m.out, existing)
		if err := os.WriteFile(path, []byte("precious"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, out, errOut := runMain(t, nil, "app-manifest", "--out", m.out)
		// It fails before anything is served: no App is created whose key
		// would have nowhere to go.
		if code != ExitFailure || out != "" || !strings.Contains(errOut, path+" already exists; refusing to overwrite it") {
			t.Fatalf("%s exists: exit %d, stdout %q, stderr %q", existing, code, out, errOut)
		}
		oneLine(t, errOut)
		if data, _ := os.ReadFile(path); string(data) != "precious" {
			t.Fatalf("%s was overwritten", path)
		}
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for out, want := range map[string]string{
		filepath.Join(t.TempDir(), "missing"): "--out: ",
		file:                                  "is not a directory",
	} {
		if code, _, errOut := runMain(t, nil, "app-manifest", "--out", out); code != ExitFailure || !strings.Contains(errOut, want) {
			t.Errorf("--out %s: exit %d, stderr %q", out, code, errOut)
		}
	}
	// A broken configuration is an error even though flags could replace it.
	if code, _, errOut := runMain(t, []string{"GHM_GITHUB_URL=nope"}, "app-manifest", "--out", t.TempDir()); code != ExitFailure || !strings.Contains(errOut, "GHM_GITHUB_URL") {
		t.Errorf("bad GHM_GITHUB_URL: exit %d, stderr %q", code, errOut)
	}
	// A port that is taken.
	m := startManifest(t, nil)
	base := m.localURL()
	code, _, errOut := runMain(t, nil, "app-manifest", "--out", t.TempDir(), "--listen", strings.TrimPrefix(base, "http://"))
	if code != ExitFailure || !strings.Contains(errOut, "app-manifest: listen on") {
		t.Errorf("--listen on a taken port: exit %d, stderr %q", code, errOut)
	}
}

func TestAppManifestTimesOut(t *testing.T) {
	m := startManifest(t, func(a *App) { a.manifestTimeout = 30 * time.Millisecond })
	if exit := m.wait(); exit != ExitFailure || !strings.Contains(m.stderr.String(), "timed out after 30ms waiting for GitHub to redirect back; nothing was written") {
		t.Fatalf("exit %d, stderr %q", exit, m.stderr.String())
	}
	m.assertNothingWritten()
}

// The callback handler on its own: a repeated redirect, and key files that
// cannot be written after the App exists.
func TestAppManifestCallbackEdges(t *testing.T) {
	gh := fakemanifest.New(t)
	newFlow := func(dir string) *manifestFlow {
		a := newApp(nil, nil, io.Discard, io.Discard, nil)
		return &manifestFlow{
			app: a, name: "ghmirror", githubURL: gh.URL, apiURL: gh.URL, host: "127.0.0.1:1", base: "http://127.0.0.1:1",
			state: "s3cret", idPath: filepath.Join(dir, AppIDFile), keyPath: filepath.Join(dir, AppKeyFile), result: make(chan error, 1),
		}
	}
	// code obtains a fresh code from the fake for a flow.
	code := func(f *manifestFlow) string {
		t.Helper()
		manifest, _ := json.Marshal(f.manifest())
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := client.PostForm(f.newURL(), url.Values{"manifest": {string(manifest)}})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		loc, err := resp.Location()
		if err != nil {
			t.Fatal(err)
		}
		return loc.Query().Get("code")
	}
	request := func(f *manifestFlow, method, c string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "http://127.0.0.1:1/callback?state=s3cret&code="+c, nil)
		f.handler(context.Background()).ServeHTTP(rec, req)
		return rec
	}
	call := func(f *manifestFlow, c string) *httptest.ResponseRecorder { return request(f, http.MethodGet, c) }

	f := newFlow(t.TempDir())
	c := code(f)
	// Anything but GET is refused and does not use up the one exchange.
	for _, method := range []string{http.MethodHead, http.MethodPost} {
		if rec := request(f, method, c); rec.Code != http.StatusMethodNotAllowed || len(gh.Apps()) != 0 {
			t.Fatalf("%s callback = %d, %d conversions", method, rec.Code, len(gh.Apps()))
		}
	}
	if rec := call(f, c); rec.Code != 200 {
		t.Fatalf("first callback = %d", rec.Code)
	}
	if err := <-f.result; err != nil {
		t.Fatal(err)
	}
	if rec := call(f, c); rec.Code != http.StatusConflict {
		t.Fatalf("second callback = %d, want 409", rec.Code)
	}
	if len(gh.Apps()) != 1 {
		t.Fatalf("%d conversions, want 1", len(gh.Apps()))
	}

	// The key cannot be saved: the error says the App exists and what to do.
	f = newFlow(filepath.Join(t.TempDir(), "gone"))
	if rec := call(f, code(f)); rec.Code != http.StatusBadGateway {
		t.Fatalf("callback with an unwritable --out = %d", rec.Code)
	}
	if err := <-f.result; err == nil || !strings.Contains(err.Error(), "was created, but its private key could not be saved") || !strings.Contains(err.Error(), "generate a new private key") {
		t.Fatalf("result = %v", err)
	}
	// A key file that appeared after the command's own check (another run
	// finishing at the same moment) is never replaced: the write itself
	// refuses, whatever was checked earlier.
	dir := t.TempDir()
	f = newFlow(dir)
	if err := os.WriteFile(f.keyPath, []byte("the other run's key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := call(f, code(f)); rec.Code != http.StatusBadGateway {
		t.Fatalf("callback with a key file in the way = %d", rec.Code)
	}
	if err := <-f.result; err == nil || !strings.Contains(err.Error(), "its private key could not be saved") {
		t.Fatalf("result = %v", err)
	}
	if data, _ := os.ReadFile(f.keyPath); string(data) != "the other run's key" {
		t.Fatalf("the existing key file was overwritten: %q", data)
	}
	if _, err := os.Stat(f.idPath); err == nil {
		t.Fatal("the App ID was written although the key was not")
	}
	for _, path := range []string{f.keyPath, filepath.Join(dir, "new")} {
		existed := path == f.keyPath
		if err := writeNewFile(path, []byte("x")); (err != nil) != existed {
			t.Fatalf("writeNewFile(%s) = %v, existing file: %v", path, err, existed)
		}
	}

	// The key is saved but the ID is not: the error carries the ID.
	dir = t.TempDir()
	f = newFlow(dir)
	f.idPath = filepath.Join(dir, "gone", AppIDFile)
	call(f, code(f))
	if err := <-f.result; err == nil || !strings.Contains(err.Error(), "its key saved to "+f.keyPath) || !strings.Contains(err.Error(), "but its ID (") {
		t.Fatalf("result = %v", err)
	}
}

// What GitHub answers is validated before anything is written.
func TestAppManifestRejectsBadConversions(t *testing.T) {
	answer := `{}`
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, answer)
	}))
	defer api.Close()
	key := "-----BEGIN RSA PRIVATE KEY-----\\nAAAA\\n-----END RSA PRIVATE KEY-----\\n"
	f := &manifestFlow{app: newApp(nil, nil, io.Discard, io.Discard, nil), apiURL: api.URL}
	for body, want := range map[string]string{
		`not json`:                     "not the expected JSON",
		`{"pem":"` + key + `"}`:        "no App ID",
		`{"id":5,"pem":"no key here"}`: "App 5 has no private key",
		`{"id":5,"pem":"` + key + `"}`: "no usable html_url",
		`{"id":5,"pem":"` + key + `","html_url":"javascript:alert(1)"}`: "no usable html_url",
	} {
		answer = body
		if _, err := f.convert(context.Background(), "c0de"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("convert(%s) = %v, want %q", body, err, want)
		}
	}
	// The response is read up to a cap: an answer that is valid JSON but
	// larger is cut off, so it does not parse, instead of being buffered
	// whole.
	good := `{"id":5,"pem":"` + key + `","html_url":"https://github.com/apps/x/"`
	answer = good + `,"padding":"` + strings.Repeat("x", maxConversionBody) + `"}`
	if _, err := f.convert(context.Background(), "c0de"); err == nil || !strings.Contains(err.Error(), "not the expected JSON") {
		t.Errorf("convert of an oversized response = %v, want it cut off at %d bytes", err, maxConversionBody)
	}
	answer = `{"id":5,"pem":"` + key + `","html_url":"https://github.com/apps/x/"}`
	if conv, err := f.convert(context.Background(), "c0de/../x"); err != nil || conv.ID != 5 || conv.HTMLURL != "https://github.com/apps/x" {
		t.Errorf("convert = %+v, %v", conv, err)
	}
}
