package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Failure kinds, the label values of ghmirror_auth_failures_total.
const (
	kindCallback    = "callback"
	kindCredential  = "credential"
	kindSession     = "session"
	kindCSRF        = "csrf"
	kindRateLimited = "rate_limited"
)

const (
	sessionCookie = "ghm_session"
	loginCookie   = "ghm_login"
	// hostPrefix makes browsers refuse the cookie unless it is Secure, has
	// Path=/ and no Domain, so no sibling host can set or overwrite it.
	hostPrefix = "__Host-"
	// maxReturnTo bounds the path carried through a sign-in.
	maxReturnTo = 2000
	basicRealm  = `Basic realm="ghmirror"`
)

func (a *Auth) cookieName(base string) string {
	if a.secure {
		return hostPrefix + base
	}
	return base
}

func (a *Auth) setCookie(w http.ResponseWriter, base, value string, ttl time.Duration) {
	// Secure follows the public URL: over plain http (local use only, and
	// warned about at startup) a Secure cookie would never come back.
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: Secure is set whenever the public URL is https
		Name:     a.cookieName(base),
		Value:    value,
		Path:     "/",
		MaxAge:   int(ttl / time.Second),
		Secure:   a.secure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func (a *Auth) clearCookie(w http.ResponseWriter, base string) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: as setCookie
		Name:     a.cookieName(base),
		Path:     "/",
		MaxAge:   -1,
		Secure:   a.secure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

// cookieValue returns the named cookie's value, "" when absent.
func (a *Auth) cookieValue(r *http.Request, base string) string {
	c, err := r.Cookie(a.cookieName(base))
	if err != nil {
		return ""
	}
	return c.Value
}

// validReturnTo accepts only a same-origin relative reference: a path that
// starts with exactly one slash, with no backslash (browsers treat it as a
// slash) or control character anywhere, that parses without scheme or host.
func validReturnTo(s string) bool {
	if s == "" || len(s) > maxReturnTo || s[0] != '/' {
		return false
	}
	if len(s) > 1 && (s[1] == '/' || s[1] == '\\') {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return false
	}
	return strings.HasPrefix(u.Path, "/") && !strings.HasPrefix(u.Path, "//")
}

// safeReturnTo maps a valid return_to onto where the browser is sent after
// signing in: the sign-in routes themselves would loop, so they become "/".
func safeReturnTo(s string) string {
	path, _, _ := strings.Cut(s, "?")
	path, _, _ = strings.Cut(path, "#")
	if path == LoginPath || path == CallbackPath {
		return "/"
	}
	return s
}

// fail counts one refused authentication attempt and logs it. It reports
// whether the client is now over the failure limit, and for how long.
func (a *Auth) fail(r *http.Request, kind, reason string) (over bool, retry time.Duration) {
	a.metrics.AuthFailures.WithLabelValues(kind).Inc()
	addr := clientKey(r.RemoteAddr)
	if kind != kindCSRF {
		over, retry = a.limiter.record(addr)
	}
	a.log.WarnContext(r.Context(), "authentication refused", "kind", kind, "reason", reason, "client", addr)
	return over, retry
}

// tooMany answers 429 for a client over the failure limit.
func (a *Auth) tooMany(w http.ResponseWriter, r *http.Request, retry time.Duration, html bool) {
	a.metrics.AuthFailures.WithLabelValues(kindRateLimited).Inc()
	w.Header().Set("Retry-After", strconv.Itoa(int((retry+time.Second-1)/time.Second)))
	if html {
		a.pages.message(w, r, http.StatusTooManyRequests, "Too many failed attempts",
			"Too many sign-in attempts failed. Wait a minute and try again.")
		return
	}
	http.Error(w, "too many failed authentication attempts", http.StatusTooManyRequests)
}

// sessionOf reads the session cookie. present is false when the request
// has none; err is set when there is one and it does not verify.
func (a *Auth) sessionOf(r *http.Request) (id authed, present bool, err error) {
	value := a.cookieValue(r, sessionCookie)
	if value == "" {
		return authed{}, false, nil
	}
	s, err := a.parseSession(value)
	if err != nil {
		return authed{}, true, err
	}
	return authed{
		Identity: Identity{
			Subject:     s.Subject,
			Name:        s.Name,
			Expires:     time.Unix(s.Expires, 0).UTC(),
			LogoutToken: a.signer.csrf(purposeCSRFLogout, value),
		},
		cookie: value,
	}, true, nil
}

// RequireSession lets a request through only with a valid session cookie.
// Without one, GET and HEAD are redirected to the sign-in page (which comes
// back to the same URL) and everything else gets 401.
func (a *Auth) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, present, err := a.sessionOf(r)
		if present && err == nil {
			next.ServeHTTP(w, r.WithContext(withAuthed(r.Context(), id)))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if present {
			// Drop the cookie, so a browser holding a stale one (an
			// expired session, a rotated key) fails once, not on every
			// request.
			a.clearCookie(w, sessionCookie)
			if over, retry := a.fail(r, kindSession, reasonOf(err)); over {
				a.tooMany(w, r, retry, true)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "sign in first", http.StatusUnauthorized)
			return
		}
		target := LoginPath
		if back := r.URL.RequestURI(); validReturnTo(back) {
			target += "?return_to=" + url.QueryEscape(back)
		}
		http.Redirect(w, r, target, http.StatusFound)
	})
}

// RequireCredential lets a request through only with HTTP Basic whose
// password is a valid clone credential or, with a MachineAudience, a machine
// token; the username is ignored. Session cookies are not accepted: git
// routes behave the same in every client.
func (a *Auth) RequireCredential(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, password, ok := r.BasicAuth()
		if ok {
			id, err := a.passwordIdentity(r.Context(), password)
			if err == nil {
				next.ServeHTTP(w, r.WithContext(withAuthed(r.Context(), authed{Identity: id})))
				return
			}
			if errors.Is(err, errNoAnswer) {
				a.noAnswer(w, r, err)
				return
			}
			if over, retry := a.fail(r, kindCredential, reasonOf(err)); over {
				a.tooMany(w, r, retry, false)
				return
			}
		}
		// No Authorization header is not a failure: git always asks
		// anonymously first and sends the password after this challenge.
		w.Header().Set("WWW-Authenticate", basicRealm)
		http.Error(w, "a clone credential is required; mint one at "+a.origin+CredentialPath, http.StatusUnauthorized)
	})
}

// passwordIdentity returns who a git password belongs to. What looks like a
// clone credential is never sent to the identity provider.
func (a *Auth) passwordIdentity(ctx context.Context, password string) (Identity, error) {
	c, err := a.parseCredential(password)
	if err == nil {
		return Identity{Subject: c.Subject, Expires: time.Unix(c.Expires, 0).UTC()}, nil
	}
	if a.machine == nil || strings.HasPrefix(password, credentialPrefix) {
		return Identity{}, err
	}
	return a.machineIdentity(ctx, password)
}

// noAnswer refuses a machine token nobody could vouch for. Not with a 401,
// on which git makes credential helpers forget the password, and not counted
// as a failure of the client.
func (a *Auth) noAnswer(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() == nil { // a client that hung up is no outage
		a.log.WarnContext(r.Context(), "machine token not checked", "error", err.Error())
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(discoveryRetry/time.Second)))
	http.Error(w, "the identity provider cannot be asked about this token right now", http.StatusServiceUnavailable)
}

// reasonOf names a token error for the log without any token content.
func reasonOf(err error) string {
	var refused refusal
	switch {
	case errors.As(err, &refused):
		return string(refused)
	case errors.Is(err, errExpired):
		return "expired"
	case errors.Is(err, errBadMAC):
		return "bad signature"
	default:
		return "malformed"
	}
}
