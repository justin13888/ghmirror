package auth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/justin13888/ghmirror/internal/testing/fakeoidc"
)

// transportFunc stands between the service and the identity provider.
type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func answer(r *http.Request, status int, header http.Header, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r,
	}
}

// A redirect from any endpoint that gets an assertion or a proof is not
// followed: what the request holds is for that endpoint alone.
func TestStrictRequestsFollowNoRedirect(t *testing.T) {
	const elsewhere = "/elsewhere"
	for _, tt := range []struct {
		endpoint string
		signIn   func(*testing.T, *env)
	}{
		{"/par", func(t *testing.T, e *env) {
			if w := e.get(LoginPath); w.Code != http.StatusBadGateway {
				t.Errorf("login = %d, want 502", w.Code)
			}
		}},
		{"/token", func(t *testing.T, e *env) {
			w := e.attempt("")
			if w.Code != http.StatusUnauthorized || cookie(w, e.auth.cookieName(sessionCookie)) != nil {
				t.Errorf("callback = %d, want 401 and no session", w.Code)
			}
		}},
		{"/userinfo", func(t *testing.T, e *env) {
			// The name is for display only, so the sign-in works without it.
			if got := signedInAs(t, e); got != "user-1 (user-1)" {
				t.Errorf("signed in as %q", got)
			}
		}},
	} {
		t.Run(tt.endpoint, func(t *testing.T) {
			e := newStrictEnv(t, testPublicURL)
			e.idp.SetFaults(fakeoidc.Faults{OmitProfileClaims: true})
			redirected, followed := 0, 0
			e.auth.client = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case tt.endpoint:
					redirected++
					// 307 keeps the method and the body.
					return answer(r, http.StatusTemporaryRedirect, http.Header{"Location": {elsewhere}}, ""), nil
				case elsewhere:
					followed++
					return answer(r, http.StatusNotFound, http.Header{}, ""), nil
				}
				return http.DefaultTransport.RoundTrip(r)
			})}
			tt.signIn(t, e)
			if redirected != 1 || followed != 0 {
				t.Errorf("%d requests redirected and %d followed, want 1 and 0", redirected, followed)
			}
		})
	}
}

// Anyone can open the sign-in page, so the provider sees at most
// maxConcurrentExchanges pushed requests at once; the others wait.
func TestExchangeSlotsBoundPushedRequests(t *testing.T) {
	const waiting = 2
	e := newStrictEnv(t, testPublicURL)
	if err := e.auth.Discover(t.Context()); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		// Made in the bubble, so that waiting for a slot counts as blocked.
		e.auth.exchangeSlots = make(chan struct{}, cap(e.auth.exchangeSlots))
		var pushed atomic.Int32
		finish := make(chan struct{})
		e.auth.client = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
			pushed.Add(1)
			<-finish
			return answer(r, http.StatusCreated, http.Header{}, `{"request_uri":"urn:x"}`), nil
		})}
		done := make(chan *httptest.ResponseRecorder, maxConcurrentExchanges+waiting)
		for range cap(done) {
			go func() { done <- e.get(LoginPath) }()
		}
		synctest.Wait()
		if n := pushed.Load(); n != maxConcurrentExchanges {
			t.Errorf("%d pushed requests at once, want %d", n, maxConcurrentExchanges)
		}
		finish <- struct{}{} // one finishes, and one that waited takes its slot
		synctest.Wait()
		if n := pushed.Load(); n != maxConcurrentExchanges+1 {
			t.Errorf("%d pushed requests after one finished, want %d", n, maxConcurrentExchanges+1)
		}
		close(finish)
		for range cap(done) {
			if w := <-done; w.Code != http.StatusFound {
				t.Errorf("login = %d, want 302: %s", w.Code, w.Body)
			}
		}
		if n := len(e.auth.exchangeSlots); n != 0 {
			t.Errorf("%d slots still held", n)
		}
	})
}
