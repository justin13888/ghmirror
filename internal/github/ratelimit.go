package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// backoffStart is the first pause after a rate-limit response that says
	// nothing about when to come back; each further one from the same
	// endpoint doubles it.
	backoffStart = time.Minute
	// maxPause bounds every pause, whatever the headers say: a primary
	// limit resets within the hour, and a bogus header must not stop the
	// mirror for good.
	maxPause = time.Hour
	// minPause keeps a reset time that is already past (clock skew) from
	// turning into an immediate retry.
	minPause = time.Second

	// ScopeGlobal is the scope of a pause that holds back every request,
	// and git fetches too: a secondary (abuse) limit, or a limit GitHub
	// gave no scope for.
	ScopeGlobal = ""
	// ScopeApp is the scope of the endpoints called with the App JWT.
	ScopeApp = "app"
)

// ScopeInstallation is the scope of the endpoints called with one
// installation's token.
func ScopeInstallation(id int64) string { return "installation/" + strconv.FormatInt(id, 10) }

// RateLimitError is returned while GitHub wants the client to stay away.
// No request in Scope is sent before Until.
type RateLimitError struct {
	Until time.Time
	// Scope is ScopeGlobal, ScopeApp or a ScopeInstallation: a primary
	// limit belongs to the credential that used its quota up, and only
	// requests with that credential wait.
	Scope string
}

func (e *RateLimitError) Error() string {
	scope := e.Scope
	if scope == ScopeGlobal {
		scope = "all requests"
	}
	return fmt.Sprintf("github: rate limited until %s (%s)", e.Until.UTC().Format(time.RFC3339), scope)
}

// limiter holds the pauses of docs/spec/03-sync.md.
type limiter struct {
	mu sync.Mutex
	// until is the end of the pause of each scope.
	until map[string]time.Time
	// streak counts, per endpoint, the consecutive rate-limit responses
	// that gave no hint; only a success of that endpoint resets it.
	streak map[string]int
	// quota is what the last response said is left of each scope's quota.
	quota map[string]quota
}

// quota is a primary limit: left of all requests until reset.
type quota struct {
	left, all float64
	reset     time.Time
}

// note remembers the quota a response reports.
func (l *limiter) note(scope string, h http.Header) {
	left, err := strconv.ParseFloat(h.Get("X-RateLimit-Remaining"), 64)
	all, err2 := strconv.ParseFloat(h.Get("X-RateLimit-Limit"), 64)
	if err != nil || err2 != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.quota == nil {
		l.quota = map[string]quota{}
	}
	l.quota[scope] = quota{left: left, all: all, reset: time.Unix(resetAt(h), 0)}
}

// scarce returns when the quota of a scope resets if less than a fifth of it
// is left, and the zero time otherwise.
func (l *limiter) scarce(now time.Time, scope string) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	q := l.quota[scope]
	if q.left*5 >= q.all || !now.Before(q.reset) {
		return time.Time{}
	}
	if latest := now.Add(maxPause); q.reset.After(latest) {
		return latest
	}
	return q.reset
}

// pausedUntil returns when the scope may send again: the later of the
// global pause and its own, or the zero time when neither is active at now.
func (l *limiter) pausedUntil(now time.Time, scope string) (time.Time, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var until time.Time
	which := ScopeGlobal
	for _, s := range []string{ScopeGlobal, scope} {
		if u := l.until[s]; now.Before(u) && u.After(until) {
			until, which = u, s
		}
	}
	return until, which
}

// ok notes a successful response of an endpoint: its blind backoff starts
// over.
func (l *limiter) ok(endpoint string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.streak, endpoint)
}

// limit describes a response that is a rate limit.
type limit struct {
	// global is false only for a primary limit: the quota of one
	// credential is used up and GitHub says when it resets.
	global bool
}

// classify decides whether a response is a rate limit. A 429 always is. A
// 403 is one only when GitHub says so: Retry-After, a quota at zero, or a
// message naming a rate limit or abuse detection. Every other 403 is an
// ordinary refusal (a missing permission, a suspended installation) and
// must never pause anything.
func classify(status int, h http.Header, body []byte) (limit, bool) {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return limit{}, false
	}
	var e struct {
		Message string `json:"message"`
		DocURL  string `json:"documentation_url"`
	}
	_ = json.Unmarshal(body, &e) // an unreadable body names nothing
	text := strings.ToLower(e.Message + " " + e.DocURL)
	secondary := strings.Contains(text, "secondary") || strings.Contains(text, "abuse")
	named := secondary || strings.Contains(text, "rate limit") || strings.Contains(text, "rate-limit")
	hasRetry := h.Get("Retry-After") != ""
	exhausted := h.Get("X-RateLimit-Remaining") == "0"
	if status == http.StatusForbidden && !hasRetry && !exhausted && !named {
		return limit{}, false
	}
	return limit{global: hasRetry || secondary || !exhausted}, true
}

// limited records a rate-limit response and returns the pause it starts:
// retry-after when given; else until x-ratelimit-reset when the quota is
// used up; else a backoff that starts at a minute and doubles per endpoint.
func (l *limiter) limited(endpoint, scope string, lim limit, h http.Header, now time.Time) *RateLimitError {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.until == nil {
		l.until, l.streak = map[string]time.Time{}, map[string]int{}
	}
	var wait time.Duration
	switch {
	case retryAfter(h, now) > 0:
		wait = retryAfter(h, now)
	case h.Get("X-RateLimit-Remaining") == "0" && resetAt(h) > 0:
		wait = time.Unix(resetAt(h), 0).Sub(now)
	default:
		wait = min(backoffStart<<min(l.streak[endpoint], 10), maxPause)
		l.streak[endpoint]++
	}
	wait = min(max(wait, minPause), maxPause)
	if lim.global {
		scope = ScopeGlobal
	}
	if until := now.Add(wait); until.After(l.until[scope]) {
		l.until[scope] = until
	}
	return &RateLimitError{Until: l.until[scope], Scope: scope}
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
