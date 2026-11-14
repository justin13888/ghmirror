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

// limitedUntil runs one listing that must be refused and returns the end of
// the pause.
func (e *env) limitedUntil() time.Time {
	e.t.Helper()
	_, err := e.c.Installations(context.Background())
	var rl *RateLimitError
	if !errors.As(err, &rl) {
		e.t.Fatalf("got %v, want a rate limit error", err)
	}
	if got := e.c.PausedUntil(); !got.Equal(rl.Until) {
		e.t.Fatalf("PausedUntil = %v, error says %v", got, rl.Until)
	}
	return rl.Until
}

func TestRateLimitHeaders(t *testing.T) {
	reset := strconv.FormatInt(t0.Add(17*time.Minute).Unix(), 10)
	past := strconv.FormatInt(t0.Add(-time.Minute).Unix(), 10)
	for name, tc := range map[string]struct {
		status int
		header map[string]string
		want   time.Duration
	}{
		"retry-after wins":         {403, map[string]string{"Retry-After": "90", "X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, 90 * time.Second},
		"retry-after on 429":       {429, map[string]string{"Retry-After": "5"}, 5 * time.Second},
		"retry-after as a date":    {429, map[string]string{"Retry-After": t0.Add(3 * time.Minute).Format(http.TimeFormat)}, 3 * time.Minute},
		"retry-after is capped":    {429, map[string]string{"Retry-After": "999999"}, time.Hour},
		"quota used up":            {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, 17 * time.Minute},
		"quota used up on 429":     {429, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": reset}, 17 * time.Minute},
		"reset already passed":     {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": past}, time.Second},
		"quota left, no hint":      {403, map[string]string{"X-RateLimit-Remaining": "12", "X-RateLimit-Reset": reset}, time.Minute},
		"no headers":               {403, nil, time.Minute},
		"no headers on 429":        {429, nil, time.Minute},
		"unusable retry-after":     {429, map[string]string{"Retry-After": "soon"}, time.Minute},
		"zero retry-after, no hit": {429, map[string]string{"Retry-After": "0"}, time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.fill(1, 1, 1)
			e.gh.Inject(fakegithub.Fault{Status: tc.status, Header: tc.header})
			if until := e.limitedUntil(); until.Sub(t0) != tc.want {
				t.Fatalf("paused for %v, want %v", until.Sub(t0), tc.want)
			}
		})
	}
}

// The pause is global: while it lasts no endpoint is called at all, and it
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
	if _, err := e.c.Repositories(ctx, 1); !errors.As(err, &rl) || rl.Until.Sub(t0) != 2*time.Minute {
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

// Without any hint the pause starts at a minute and doubles, up to an hour;
// a success starts it over.
func TestRateLimitBackoffGrowsAndResets(t *testing.T) {
	e := newEnv(t)
	e.fill(1, 1, 1)
	e.gh.Inject(fakegithub.Fault{Status: 403, Times: -1})
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		now := e.clock.Now()
		until := e.limitedUntil()
		if until.Sub(now) != w {
			t.Fatalf("pause %d = %v, want %v", i+1, until.Sub(now), w)
		}
		e.clock.Set(until)
	}
	e.gh.ClearFaults()
	if _, err := e.c.Installations(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.gh.Inject(fakegithub.Fault{Status: 403})
	now := e.clock.Now()
	if until := e.limitedUntil(); until.Sub(now) != time.Minute {
		t.Fatalf("pause after a success = %v, want 1m", until.Sub(now))
	}
}
