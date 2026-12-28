package lfs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/justin13888/ghmirror/internal/gitx"
	"github.com/justin13888/ghmirror/internal/state"
)

const secretToken = "ghs_secretInstallationToken"

func serveFunc(t *testing.T, fn http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(fn)
	t.Cleanup(func() {
		s.CloseClientConnections()
		s.Close()
	})
	return s.URL
}

func batchOf(t *testing.T, remote string) (map[string]BatchObject, error) {
	t.Helper()
	return newClient(nil, time.Minute).batch(ctx, remote, &gitx.Credentials{Username: "x-access-token", Password: secretToken},
		[]state.LFSObject{object("content")})
}

func TestBatchRequest(t *testing.T) {
	remote := serveFunc(t, func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/a/b.git/info/lfs/objects/batch" || r.Method != http.MethodPost || user != "x-access-token" || pass != secretToken ||
			r.Header.Get("Accept") != MediaType || r.Header.Get("Content-Type") != MediaType {
			t.Errorf("request %s %s %v", r.Method, r.URL, r.Header)
		}
		if want := `{"operation":"download","transfers":["basic"],"objects":[{"oid":"` + object("content").OID + `","size":7}],"hash_algo":"sha256"}`; string(body) != want {
			t.Errorf("body %s\nwant %s", body, want)
		}
		_, _ = io.WriteString(w, `{"objects":[{"oid":"`+object("content").OID+`","size":7,"error":{"code":410,"message":"gone"}}]}`)
	})
	got, err := batchOf(t, remote+"/a/b.git")
	if err != nil || got[object("content").OID].Error.Code != 410 {
		t.Fatalf("%+v, %v", got, err)
	}
}

// The credentials are for the remote: a redirect gets neither them nor the
// request, and no failure names them or a URL.
func TestBatchFailures(t *testing.T) {
	elsewhere := serveFunc(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("a batch request was redirected to %s", r.URL)
	})
	for name, tc := range map[string]struct {
		answer http.HandlerFunc
		want   string
	}{
		"redirect": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, elsewhere+"/?signature=secret", http.StatusTemporaryRedirect)
		}, "HTTP 307"},
		"rate limit": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"message":"slow\ndown"}`)
		}, "HTTP 429: slow down"},
		"not JSON": {func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>") }, "not a batch response"},
		"another transfer": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"transfer":"ssh","objects":[]}`)
		}, "another transfer"},
		"hangup": {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "batch request: "},
	} {
		_, err := batchOf(t, serveFunc(t, tc.answer)+"/a/b.git")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "127.0.0.1") && name != "hangup" {
			t.Errorf("%s: the error says too much: %v", name, err)
		}
		var status *statusError
		if name == "rate limit" && (!errors.As(err, &status) || status.retryAfter != 2*time.Minute) {
			t.Errorf("Retry-After was not kept: %+v", status)
		}
	}
}

func TestDownload(t *testing.T) {
	c := newClient(nil, time.Minute)
	other := serveFunc(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Signature") != "" || r.Header.Get("Authorization") != "" {
			t.Errorf("another host got the headers of the action: %v", r.Header)
		}
		_, _ = io.WriteString(w, "redirected")
	})
	store := serveFunc(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/moved":
			http.Redirect(w, r, other, http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/direct":
			_, _ = io.WriteString(w, r.Header.Get("X-Signature"))
		default:
			http.Error(w, "signature=secret", http.StatusForbidden)
		}
	})
	get := func(remote, href string) (string, error) {
		body, err := c.download(ctx, remote, Action{Href: href, Header: map[string]string{"X-Signature": "signed", "Authorization": "RemoteAuth x"}})
		if err != nil {
			return "", err
		}
		defer func() { _ = body.Close() }()
		content, err := io.ReadAll(body)
		return string(content), err
	}
	for path, want := range map[string]string{"/direct": "signed", "/moved": "redirected"} {
		if got, err := get("http://github.example/a/b.git", store+path); err != nil || got != want {
			t.Errorf("%s: %q, %v", path, got, err)
		}
	}
	for name, tc := range map[string][2]string{
		"plain http for an https remote": {"https://github.example/a/b.git", store + "/direct"},
		"no URL":                         {"http://github.example/a/b.git", ""},
		"a file":                         {"http://github.example/a/b.git", "file:///etc/passwd"},
		"a redirect loop":                {"http://github.example/a/b.git", store + "/loop"},
		"refused":                        {"http://github.example/a/b.git", store + "/x?signature=secret"},
	} {
		if got, err := get(tc[0], tc[1]); err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

func TestDownloadStalls(t *testing.T) {
	c := newClient(nil, 50*time.Millisecond)
	store := serveFunc(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "some")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	body, err := c.download(ctx, store, Action{Href: store})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	if _, err := io.ReadAll(body); !errors.Is(err, errStalled) || errors.Is(err, context.Canceled) {
		t.Errorf("a stalled download ended with %v", err)
	}
}
