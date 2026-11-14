package github

import (
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// backoffStart is the first pause after a 403/429 that says nothing
	// about when to come back; each further one doubles it.
	backoffStart = time.Minute
	// maxPause bounds every pause, whatever the headers say: a primary
	// limit resets within the hour, and a bogus header must not stop the
	// mirror for good.
	maxPause = time.Hour
	// minPause keeps a reset time that is already past (clock skew) from
	// turning into an immediate retry.
	minPause = time.Second
)

// RateLimitError is returned while GitHub wants the client to stay away. No
// request is sent before Until.
type RateLimitError struct {
	Until time.Time
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("github: rate limited until %s", e.Until.UTC().Format(time.RFC3339))
}

// limiter is the global pause of docs/spec.md section 3.
type limiter struct {
	mu     sync.Mutex
	until  time.Time
	streak int
}

// pausedUntil returns when the pause ends, or the zero time when there is
// none at now.
func (l *limiter) pausedUntil(now time.Time) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.until) {
		return l.until
	}
	return time.Time{}
}

// ok notes a successful response: the next blind backoff starts over.
func (l *limiter) ok() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.streak = 0
}

// limited records a 403/429 and returns when the pause ends: after
// retry-after when given; else at x-ratelimit-reset when the quota is used
// up; else after a backoff that starts at a minute and doubles.
func (l *limiter) limited(h http.Header, now time.Time) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	var wait time.Duration
	switch {
	case retryAfter(h, now) > 0:
		wait = retryAfter(h, now)
	case h.Get("X-RateLimit-Remaining") == "0" && resetAt(h) > 0:
		wait = time.Unix(resetAt(h), 0).Sub(now)
	default:
		wait = min(backoffStart<<min(l.streak, 10), maxPause)
		l.streak++
	}
	wait = min(max(wait, minPause), maxPause)
	if until := now.Add(wait); until.After(l.until) {
		l.until = until
	}
	return l.until
}

// retryAfter parses the header as seconds or as an HTTP date; 0 when it is
// absent or unusable.
func retryAfter(h http.Header, now time.Time) time.Duration {
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(min(secs, int64(maxPause/time.Second))) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

func resetAt(h http.Header) int64 {
	v, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}
