package auth

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// maxFormBytes caps the body of the two POST endpoints.
const maxFormBytes = 8 << 10

// Handler serves the four /auth/ routes and nothing else. Every response
// is marked no-store: these pages carry credentials and sign-in state.
func (a *Auth) Handler() http.Handler {
	credential := a.RequireSession(http.HandlerFunc(a.serveCredential))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		switch r.URL.Path {
		case LoginPath:
			if allow(w, r, http.MethodGet, http.MethodHead) {
				a.serveLogin(w, r)
			}
		case CallbackPath:
			if allow(w, r, http.MethodGet) {
				a.serveCallback(w, r)
			}
		case LogoutPath:
			if allow(w, r, http.MethodPost) {
				a.serveLogout(w, r)
			}
		case CredentialPath:
			if allow(w, r, http.MethodGet, http.MethodHead, http.MethodPost) {
				credential.ServeHTTP(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	})
}

// allow answers 405 unless the request uses one of the methods.
func allow(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	for _, m := range methods {
		if r.Method == m {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

func (a *Auth) serveLogin(w http.ResponseWriter, r *http.Request) {
	returnTo := "/"
	if raw := r.URL.Query().Get("return_to"); raw != "" {
		if !validReturnTo(raw) {
			a.pages.message(w, r, http.StatusBadRequest, "Sign-in refused",
				"The address to return to after signing in is not on this site.")
			return
		}
		returnTo = safeReturnTo(raw)
	}
	provider, err := a.discover(r.Context(), false)
	if err != nil {
		a.log.ErrorContext(r.Context(), "identity provider unavailable", "err", err)
		a.pages.message(w, r, http.StatusBadGateway, "Sign-in unavailable",
			"The identity provider cannot be reached right now. Try again shortly.")
		return
	}
	state, err1 := randomToken()
	nonce, err2 := randomToken()
	verifier, err3 := randomToken()
	if err := errors.Join(err1, err2, err3); err != nil {
		a.internalError(w, r, err)
		return
	}
	var target string
	if a.key == nil {
		target = provider.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
	} else {
		release, ok := a.exchangeSlot(r)
		if !ok {
			return
		}
		target, err = a.push(r.Context(), provider, state, nonce, verifier)
		release()
		if err != nil {
			a.log.ErrorContext(r.Context(), "the identity provider did not take the sign-in request", "err", err)
			a.pages.message(w, r, http.StatusBadGateway, "Sign-in unavailable",
				"The identity provider did not accept the sign-in request. Try again shortly.")
			return
		}
	}
	cookie, err := a.signer.seal(purposeLoginState, loginState{
		State: state, Nonce: nonce, Verifier: verifier, ReturnTo: returnTo,
		Expires: a.clock.Now().Add(loginStateTTL).Unix(),
	})
	if err != nil {
		a.internalError(w, r, err)
		return
	}
	a.setCookie(w, loginCookie, cookie, loginStateTTL)
	http.Redirect(w, r, target, http.StatusFound)
}

// exchangeSlot waits for one of the few requests to the identity provider
// that run at once: that is what keeps this service from being used to
// hammer it. Nothing an anonymous client can do counts against other
// people's sign-ins; a burst only queues. ok is false when the browser went
// away while waiting.
func (a *Auth) exchangeSlot(r *http.Request) (release func(), ok bool) {
	select {
	case a.exchangeSlots <- struct{}{}:
		return func() { <-a.exchangeSlots }, true
	case <-r.Context().Done():
		return nil, false
	}
}

func (a *Auth) internalError(w http.ResponseWriter, r *http.Request, err error) {
	a.log.ErrorContext(r.Context(), "auth: internal error", "err", err)
	a.pages.message(w, r, http.StatusInternalServerError, "Something went wrong", "Try again.")
}

// callbackFailed counts a failed callback and renders the generic failure
// page. reason goes to the log only; nothing the identity provider or the
// client sent is echoed.
func (a *Auth) callbackFailed(w http.ResponseWriter, r *http.Request, status int, reason string) {
	a.fail(r, kindCallback, reason)
	a.pages.message(w, r, status, "Sign-in failed",
		"You could not be signed in. Start again from the page you wanted to open.")
}

// idpErrorCode is the shape of an OAuth error code; anything else is not
// logged verbatim.
var idpErrorCode = regexp.MustCompile(`^[a-z_]{1,40}$`)

func equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (a *Auth) serveCallback(w http.ResponseWriter, r *http.Request) {
	cookie := a.cookieValue(r, loginCookie)
	a.clearCookie(w, loginCookie) // one attempt per cookie, whatever happens
	if cookie == "" {
		a.callbackFailed(w, r, http.StatusBadRequest, "no login-state cookie")
		return
	}
	login, err := a.parseLoginState(cookie)
	if err != nil {
		a.callbackFailed(w, r, http.StatusBadRequest, "login-state cookie: "+reasonOf(err))
		return
	}
	q := r.URL.Query()
	if !equal(q.Get("state"), login.State) {
		a.callbackFailed(w, r, http.StatusBadRequest, "state mismatch")
		return
	}
	if a.key != nil && !equal(q.Get("iss"), a.issuer) {
		// RFC 9207: the answer may be another provider's.
		a.callbackFailed(w, r, http.StatusBadRequest, "the answer names no issuer, or another one")
		return
	}
	if code := q.Get("error"); code != "" {
		if !idpErrorCode.MatchString(code) {
			code = "unrecognised"
		}
		a.callbackFailed(w, r, http.StatusUnauthorized, "identity provider answered "+code)
		return
	}
	code := q.Get("code")
	if code == "" {
		a.callbackFailed(w, r, http.StatusBadRequest, "no authorization code")
		return
	}
	provider, err := a.discover(r.Context(), false)
	if err != nil {
		a.log.ErrorContext(r.Context(), "identity provider unavailable", "err", err)
		a.pages.message(w, r, http.StatusBadGateway, "Sign-in unavailable",
			"The identity provider cannot be reached right now. Try again shortly.")
		return
	}
	release, ok := a.exchangeSlot(r)
	if !ok {
		return
	}
	defer release()
	ctx := oidc.ClientContext(r.Context(), a.client)
	tokenCtx := ctx // what the access token is used with
	var token *oauth2.Token
	if a.key == nil {
		token, err = provider.oauth.Exchange(ctx, code, oauth2.VerifierOption(login.Verifier))
	} else {
		tokenCtx, token, err = a.redeemStrict(ctx, provider, code, login.Verifier)
	}
	if errors.Is(err, errNotBound) {
		a.callbackFailed(w, r, http.StatusUnauthorized, "the access token is not bound to the DPoP key")
		return
	}
	if err != nil {
		status := http.StatusBadGateway
		var refused *oauth2.RetrieveError
		if errors.As(err, &refused) && refused.Response != nil && refused.Response.StatusCode < 500 {
			status = http.StatusUnauthorized
		}
		a.callbackFailed(w, r, status, "token exchange failed")
		return
	}
	raw, _ := token.Extra("id_token").(string)
	if raw == "" {
		a.callbackFailed(w, r, http.StatusUnauthorized, "no ID token in the token response")
		return
	}
	idToken, err := provider.verifier.Verify(ctx, raw)
	if err != nil {
		a.callbackFailed(w, r, http.StatusUnauthorized, "ID token does not verify")
		return
	}
	if !equal(idToken.Nonce, login.Nonce) {
		a.callbackFailed(w, r, http.StatusUnauthorized, "nonce mismatch")
		return
	}
	var claims profile
	if err := idToken.Claims(&claims); err != nil {
		a.callbackFailed(w, r, http.StatusUnauthorized, "ID token claims do not parse")
		return
	}
	if !validSubject(idToken.Subject) {
		a.callbackFailed(w, r, http.StatusUnauthorized, "ID token subject is empty or too long")
		return
	}
	s := session{
		Subject: idToken.Subject,
		Name:    a.nameOf(tokenCtx, provider, token, idToken.Subject, claims),
		Expires: a.clock.Now().Add(sessionTTL).Unix(),
	}
	value, err := a.signer.seal(purposeSession, s)
	if err != nil {
		a.internalError(w, r, err)
		return
	}
	a.setCookie(w, sessionCookie, value, sessionTTL)
	a.log.InfoContext(r.Context(), "signed in", "subject", s.Subject)
	returnTo := "/"
	if validReturnTo(login.ReturnTo) {
		returnTo = safeReturnTo(login.ReturnTo)
	}
	http.Redirect(w, r, returnTo, http.StatusSeeOther)
}

// displayName picks the first non-blank candidate, without control
// characters and at most maxNameRunes long.
func displayName(candidates ...string) string {
	for _, c := range candidates {
		c = strings.TrimSpace(strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return -1
			}
			return r
		}, c))
		if c == "" {
			continue
		}
		if runes := []rune(c); len(runes) > maxNameRunes {
			c = string(runes[:maxNameRunes])
		}
		return c
	}
	return ""
}

// checkPost guards a state-changing POST: the Origin header, when the
// browser sent one, must be ours, and the form must carry the CSRF token
// derived from this session for this purpose.
func (a *Auth) checkPost(w http.ResponseWriter, r *http.Request, p purpose, cookie string) bool {
	reason := ""
	if origin := r.Header.Get("Origin"); origin != "" && origin != a.origin {
		reason = "cross-origin POST"
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
		if err := r.ParseForm(); err != nil {
			reason = "unreadable form"
		} else if !a.signer.checkCSRF(p, cookie, r.PostForm.Get("csrf")) {
			reason = "missing or wrong CSRF token"
		}
	}
	if reason == "" {
		return true
	}
	a.fail(r, kindCSRF, reason)
	a.pages.message(w, r, http.StatusForbidden, "Request refused",
		"The form was not sent from this site, or it is out of date. Go back, reload the page and try again.")
	return false
}

func (a *Auth) serveLogout(w http.ResponseWriter, r *http.Request) {
	id, present, err := a.sessionOf(r)
	if present && err == nil && !a.checkPost(w, r, purposeCSRFLogout, id.cookie) {
		return
	}
	// Without a valid session there is nothing to protect: dropping the
	// cookie is all that is left to do.
	if present {
		a.clearCookie(w, sessionCookie)
	}
	if err == nil && present {
		a.log.InfoContext(r.Context(), "signed out", "subject", id.Subject)
	}
	a.pages.message(w, r, http.StatusOK, "Signed out",
		"You are signed out of this browser. Clone credentials you minted keep working until they expire.")
}

// serveCredential runs behind RequireSession: GET shows the form, POST
// mints a clone credential and shows it once.
func (a *Auth) serveCredential(w http.ResponseWriter, r *http.Request) {
	id, ok := authedFrom(r.Context())
	if !ok {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	data := credentialData{
		Title:       "Clone credential",
		Name:        id.Name,
		LogoutToken: id.LogoutToken,
		CSRF:        a.signer.csrf(purposeCSRFCredential, id.cookie),
		Hours:       int(credentialTTL / time.Hour),
		PlainURL:    a.origin + "/OWNER/REPO.git",
	}
	if r.Method != http.MethodPost {
		a.pages.render(w, r, http.StatusOK, "credential_form.html", data)
		return
	}
	if !a.checkPost(w, r, purposeCSRFCredential, id.cookie) {
		return
	}
	cred, expires, err := a.mintCredential(id.Subject)
	if err != nil {
		a.internalError(w, r, err)
		return
	}
	data.Credential = cred
	data.Expires = expires.UTC().Format("2006-01-02 15:04 UTC")
	// The credential is base64url, dots and "ghm_": safe inside a URL.
	data.CloneURL = a.publicURL.Scheme + "://git:" + cred + "@" + a.publicURL.Host + "/OWNER/REPO.git"
	a.log.InfoContext(r.Context(), "clone credential minted", "subject", id.Subject)
	a.pages.render(w, r, http.StatusOK, "credential.html", data)
}
