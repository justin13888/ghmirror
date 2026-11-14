package github

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/justin13888/ghmirror/internal/testing/fakegithub"
)

// limited runs one installations listing that must be refused as a rate
// limit and returns the refusal.
func (e *env) limited() *RateLimitError {
	e.t.Helper()
	_, err := e.c.Installations(context.Background())
	var rl *RateLimitError
	if !errors.As(err, &rl) {
		e.t.Fatalf("got %v, want a rate limit error", err)
	}
	want := rl.Until
	if rl.Scope != ScopeGlobal {
		want = time.Time{} // a scoped limit is not the global pause
	}
	if got := e.c.PausedUntil(); !got.Equal(want) {
		e.t.Fatalf("PausedUntil = %v with a limit of scope %q until %v", got, rl.Scope, rl.Until)
	}
	return rl
}

func TestRateLimitHeaders(t *testing.T) {
	reset := strconv.FormatInt(t0.Add(17*time.Minute).Unix(), 10)
	past := strconv.FormatInt(t0.Add(-time.Minute).Unix(), 10)
	never := strconv.FormatInt(t0.Add(10*365*24*time.Hour).Unix(), 10)
	type h = map[string]string
	for name, tc := range map[string]struct {
		status  int
		header  h
		message string
		want    time.Duration
		scope   string
	}{
		"retry-after wins":          {403, h{"Retry-After": "90", "X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, "", 90 * time.Second, ScopeGlobal},
		"retry-after on 429":        {429, h{"Retry-After": "5"}, "", 5 * time.Second, ScopeGlobal},
		"retry-after as a date":     {429, h{"Retry-After": t0.Add(3 * time.Minute).Format(http.TimeFormat)}, "", 3 * time.Minute, ScopeGlobal},
		"retry-after is capped":     {429, h{"Retry-After": "999999"}, "", time.Hour, ScopeGlobal},
		"quota used up":             {403, h{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, "", 17 * time.Minute, ScopeApp},
		"quota used up on 429":      {429, h{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, "", 17 * time.Minute, ScopeApp},
		"reset already passed":      {403, h{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": past}, "", time.Second, ScopeApp},
		"bogus reset is capped":     {403, h{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": never}, "", time.Hour, ScopeApp},
		"bogus reset, 429":          {429, h{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": never}, "", time.Hour, ScopeApp},
		"quota used up, no reset":   {403, h{"X-RateLimit-Remaining": "0"}, "", time.Minute, ScopeApp},
		"secondary limit by name":   {403, nil, "You have exceeded a secondary rate limit. Please wait.", time.Minute, ScopeGlobal},
		"abuse detection by name":   {403, h{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, "You have triggered an abuse detection mechanism.", 17 * time.Minute, ScopeGlobal},
		"rate limit by name":        {403, nil, "API rate limit exceeded for installation ID 1.", time.Minute, ScopeGlobal},
		"no headers on 429":         {429, nil, "", time.Minute, ScopeGlobal},
		"429 with quota left":       {429, h{"X-RateLimit-Remaining": "12", "X-RateLimit-Reset": reset}, "", time.Minute, ScopeGlobal},
		"unusable retry-after":      {429, h{"Retry-After": "soon"}, "", time.Minute, ScopeGlobal},
		"zero retry-after, no hint": {429, h{"Retry-After": "0"}, "", time.Minute, ScopeGlobal},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.fill(1, 1, 1)
			e.gh.Inject(fakegithub.Fault{Status: tc.status, Header: tc.header, Message: tc.message})
			if rl := e.limited(); rl.Until.Sub(t0) != tc.want || rl.Scope != tc.scope {
				t.Fatalf("paused for %v in scope %q, want %v in %q", rl.Until.Sub(t0), rl.Scope, tc.want, tc.scope)
			}
		})
	}
}

// A 403 that names no rate limit is a refusal, not a limit: it fails the
// call it answers and pauses nothing, however often it comes.
func TestForbiddenWithoutRateLimitSignalPausesNothing(t *testing.T) {
	reset := strconv.FormatInt(t0.Add(17*time.Minute).Unix(), 10)
	for name, f := range map[string]fakegithub.Fault{
		"no headers":       {Status: 403},
		"quota left":       {Status: 403, Header: map[string]string{"X-RateLimit-Remaining": "12", "X-RateLimit-Reset": reset}},
		"permission error": {Status: 403, Message: "Resource not accessible by integration"},
		"suspended":        {Status: 403, Message: "This installation has been suspended"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.fill(1, 1, 1)
			e.fill(2, 10, 1)
			ctx := context.Background()
			f.Endpoint, f.Times = fakegithub.Repositories, 5
			e.gh.Inject(f)
			for range 5 {
				_, err := e.c.Repositories(ctx, 1)
				var rl *RateLimitError
				if !isStatus(err, http.StatusForbidden) || errors.As(err, &rl) {
					t.Fatalf("got %v, want a plain 403", err)
				}
				if !e.c.PausedUntil().IsZero() {
					t.Fatal("a 403 without a rate-limit signal started a pause")
				}
			}
			// Nothing was held back: the same clock instant, every endpoint.
			if _, err := e.c.Installations(ctx); err != nil {
				t.Fatal(err)
			}
			if repos, err := e.c.Repositories(ctx, 2); err != nil || len(repos) != 1 {
				t.Fatalf("the other installation: %v", err)
			}
			if repos, err := e.c.Repositories(ctx, 1); err != nil || len(repos) != 1 {
				t.Fatalf("the same installation once the 403s stop: %v", err)
			}
		})
	}
}

// A primary limit belongs to the credential that used its quota up: the
// other installations and the App's own endpoints carry on.
func TestPrimaryLimitPausesOnlyItsCredential(t *testing.T) {
	e := newEnv(t)
	e.fill(1, 1, 1)
	e.fill(2, 10, 1)
	ctx := context.Background()
	reset := t0.Add(17 * time.Minute)
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Repositories, Status: 403, Header: map[string]string{
		"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(reset.Unix(), 10),
	}})
	var rl *RateLimitError
	if _, err := e.c.Repositories(ctx, 1); !errors.As(err, &rl) || rl.Scope != ScopeInstallation(1) || !rl.Until.Equal(reset) {
		t.Fatalf("got %v", err)
	}
	if !e.c.PausedUntil().IsZero() {
		t.Fatal("a primary limit of one installation became the global pause")
	}
	e.clock.Advance(17*time.Minute - time.Second)
	e.gh.ResetCalls()
	if _, err := e.c.Repositories(ctx, 1); !errors.As(err, &rl) || rl.Scope != ScopeInstallation(1) {
		t.Fatalf("installation 1 before its reset: %v", err)
	}
	if e.gh.Count("") != 0 {
		t.Fatal("a request was sent with the limited credential")
	}
	if _, err := e.c.Installations(ctx); err != nil {
		t.Fatalf("App endpoints during an installation's limit: %v", err)
	}
	if repos, err := e.c.Repositories(ctx, 2); err != nil || len(repos) != 1 {
		t.Fatalf("installation 2 during installation 1's limit: %v", err)
	}
	if _, err := e.c.RefreshToken(ctx, 1, ""); err != nil {
		t.Fatalf("a token for installation 1 is an App call: %v", err)
	}
	e.clock.Advance(time.Second)
	if repos, err := e.c.Repositories(ctx, 1); err != nil || len(repos) != 1 {
		t.Fatalf("installation 1 at its reset: %v", err)
	}
	// The App's own limit holds back the App's endpoints only.
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Installations, Status: 429, Header: map[string]string{
		"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(e.clock.Now().Add(time.Minute).Unix(), 10),
	}})
	if rl := e.limited(); rl.Scope != ScopeApp {
		t.Fatalf("scope = %q", rl.Scope)
	}
	if repos, err := e.c.Repositories(ctx, 2); err != nil || len(repos) != 1 {
		t.Fatalf("installation 2 during the App's limit: %v", err)
	}
}

// The global pause: while it lasts no endpoint is called at all, and it
// ends exactly when it said it would.
func TestRateLimitPauseIsGlobalAndEndsOnTime(t *testing.T) {
	e := newEnv(t)
	e.fill(1, 1, 1)
	e.fill(2, 10, 1)
	ctx := context.Background()
	cached, err := e.c.Token(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Repositories, Status: 429, Header: map[string]string{"Retry-After": "120"}})
	var rl *RateLimitError
	if _, err := e.c.Repositories(ctx, 1); !errors.As(err, &rl) || rl.Until.Sub(t0) != 2*time.Minute || rl.Scope != ScopeGlobal {
		t.Fatalf("got %v", err)
	}
	e.gh.ResetCalls()
	e.clock.Advance(2*time.Minute - time.Second)
	// A cached token is still handed out: no request is needed for it.
	if tok, err := e.c.Token(ctx, 2); err != nil || tok != cached {
		t.Errorf("cached token during the pause: %v", err)
	}
	for name, call := range map[string]func() error{
		"installations": func() error { _, err := e.c.Installations(ctx); return err },
		"repositories":  func() error { _, err := e.c.Repositories(ctx, 2); return err },
		"token":         func() error { _, err := e.c.RefreshToken(ctx, 2, cached); return err },
		"new token":     func() error { _, err := e.c.Token(ctx, 3); return err },
	} {
		if err := call(); !errors.As(err, &rl) || !rl.Until.Equal(t0.Add(2*time.Minute)) {
			t.Errorf("%s during the pause: %v", name, err)
		}
	}
	if n := e.gh.Count(""); n != 0 {
		t.Fatalf("%d requests were sent during the pause: %+v", n, e.gh.Calls())
	}
	e.clock.Advance(time.Second)
	if !e.c.PausedUntil().IsZero() {
		t.Fatal("still paused at the announced time")
	}
	if repos, err := e.c.Repositories(ctx, 1); err != nil || len(repos) != 1 {
		t.Fatalf("after the pause: %v", err)
	}
	if got := testutil.ToFloat64(e.c.metrics.GitHubRateLimitRemaining); got != fakegithub.RateLimitRemaining {
		t.Errorf("remaining-quota gauge = %v", got)
	}
	if got := testutil.ToFloat64(e.c.metrics.GitHubRequests.WithLabelValues("/installation/repositories", "429")); got != 1 {
		t.Errorf("429 counter = %v", got)
	}
}

// Without any hint the pause starts at a minute and doubles, up to an hour.
// The count is per endpoint: only a success of the endpoint that was
// limited starts it over, not a success somewhere else.
func TestRateLimitBackoffGrowsPerEndpoint(t *testing.T) {
	e := newEnv(t)
	e.fill(1, 1, 1)
	ctx := context.Background()
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Repositories, Status: 429, Times: -1})
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		// The App's endpoints keep succeeding in between.
		if _, err := e.c.Installations(ctx); err != nil {
			t.Fatal(err)
		}
		now := e.clock.Now()
		var rl *RateLimitError
		if _, err := e.c.Repositories(ctx, 1); !errors.As(err, &rl) || rl.Until.Sub(now) != w {
			t.Fatalf("pause %d: %v, want %v", i+1, err, w)
		}
		e.clock.Set(rl.Until)
	}
	e.gh.ClearFaults()
	if _, err := e.c.Repositories(ctx, 1); err != nil {
		t.Fatal(err)
	}
	e.gh.Inject(fakegithub.Fault{Endpoint: fakegithub.Repositories, Status: 429})
	now := e.clock.Now()
	var rl *RateLimitError
	if _, err := e.c.Repositories(ctx, 1); !errors.As(err, &rl) || rl.Until.Sub(now) != time.Minute {
		t.Fatalf("pause after a success of the endpoint = %v, want 1m", err)
	}
}
