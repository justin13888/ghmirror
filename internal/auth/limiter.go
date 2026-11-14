package auth

import (
	"net"
	"net/netip"
	"sync"
	"time"

	"github.com/justin13888/ghmirror/internal/clock"
)

// Failure limits, per fixed window.
const (
	limiterWindow = time.Minute
	// perAddrLimit is how many failures one client address may cause in a
	// window before its further failures are answered with 429.
	perAddrLimit = 10
	// globalLimit bounds failures from all addresses together.
	globalLimit = 200
	// maxTrackedAddrs bounds the per-address table.
	maxTrackedAddrs = 10000
)

// limiter counts authentication failures per client address and globally,
// in fixed one-minute windows on the injected clock.
//
// What it does, deliberately:
//
//   - Only failures are counted: a presented session cookie or clone
//     credential that does not verify, and every failed OIDC callback. A
//     request with no credential at all is not a failure (git always probes
//     anonymously before it sends the password).
//   - A valid session or clone credential is never refused. Verifying one is
//     a single HMAC, so there is nothing to protect by refusing, and behind
//     an ingress every user arrives from the same remote address: locking
//     that address out because one stale cron job keeps failing would be a
//     self-inflicted outage.
//   - Once an address, or everyone together, is over the limit, further
//     failures get 429 with Retry-After instead of 401 or a redirect.
//   - The OIDC callback has a limiter of its own, which counts only the
//     sign-ins that failed after the token exchange was attempted. It is
//     asked before the exchange, the one expensive step an anonymous client
//     can trigger (an outbound request to the identity provider), and the
//     callback answers 429 without making it. Keeping it apart from the
//     failures above means a storm of stale clone credentials cannot stop
//     people from signing in.
//
// The client address is the peer of the connection. X-Forwarded-For is never
// read: anyone can send it. IPv6 clients are keyed by their /64.
type limiter struct {
	clock clock.Clock

	mu     sync.Mutex
	addrs  map[string]*window
	global window
}

type window struct {
	start time.Time
	n     int
}

func newLimiter(c clock.Clock) *limiter {
	return &limiter{clock: c, addrs: map[string]*window{}}
}

// roll resets the window when it has ended.
func (w *window) roll(now time.Time) {
	if now.Sub(w.start) >= limiterWindow || now.Before(w.start) {
		w.start, w.n = now, 0
	}
}

// retryAfter is how long until the window ends, at least a second.
func (w *window) retryAfter(now time.Time) time.Duration {
	return max(w.start.Add(limiterWindow).Sub(now), time.Second)
}

// record counts one failure from addr. It reports whether the address or
// the global bucket is now over its limit, and if so how long until the
// window ends.
func (l *limiter) record(addr string) (over bool, retry time.Duration) {
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.global.roll(now)
	l.global.n++
	if l.global.n > globalLimit {
		over, retry = true, l.global.retryAfter(now)
	}
	w := l.addrs[addr]
	if w == nil {
		if len(l.addrs) >= maxTrackedAddrs {
			l.prune(now)
		}
		if len(l.addrs) >= maxTrackedAddrs {
			return over, retry // table full: this address counts globally only
		}
		w = &window{start: now}
		l.addrs[addr] = w
	}
	w.roll(now)
	w.n++
	if w.n > perAddrLimit {
		over, retry = true, max(retry, w.retryAfter(now))
	}
	return over, retry
}

// blocked reports, without counting anything, whether addr or the global
// bucket has used up its failures for the current window.
func (l *limiter) blocked(addr string) (bool, time.Duration) {
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.global.roll(now)
	if l.global.n >= globalLimit {
		return true, l.global.retryAfter(now)
	}
	if w := l.addrs[addr]; w != nil {
		w.roll(now)
		if w.n >= perAddrLimit {
			return true, w.retryAfter(now)
		}
	}
	return false, 0
}

// prune drops the addresses whose window has ended.
func (l *limiter) prune(now time.Time) {
	for addr, w := range l.addrs {
		if now.Sub(w.start) >= limiterWindow || now.Before(w.start) {
			delete(l.addrs, addr)
		}
	}
}

// clientKey turns a connection's remote address into a limiter key: the
// IPv4 address, or the /64 of an IPv6 address.
func clientKey(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return "unknown"
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is4() {
		return ip.String()
	}
	prefix, err := ip.Prefix(64)
	if err != nil {
		return ip.String()
	}
	return prefix.String()
}
