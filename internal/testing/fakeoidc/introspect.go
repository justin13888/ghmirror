package fakeoidc

import (
	"crypto/subtle"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"time"
)

// MachineToken is what the provider knows about an access token of a
// machine user.
type MachineToken struct {
	Subject string
	// Audience is "aud"; one entry is sent as a string, as providers do.
	Audience []string
	Expires  time.Time
	// Extra is added to the answer about the token, over what is there; a
	// nil value removes a member.
	Extra map[string]any
}

// IntrospectionFaults are the ways token introspection can go wrong. The
// zero value is a provider that works.
type IntrospectionFaults struct {
	// Missing leaves the endpoint out of the metadata.
	Missing bool
	// Methods, when set, is what the metadata lists as the endpoint's
	// client authentication.
	Methods []string
	// Registered, when set, is the only method taken from the client,
	// whatever the metadata lists.
	Registered string
	// Status, when set, is all the endpoint answers.
	Status int
	// Body, when set, is sent with status 200 for every token.
	Body string
}

// machine is the provider's state of machine tokens, guarded by its mutex.
type machine struct {
	tokens map[string]MachineToken
	faults IntrospectionFaults
	hits   int
}

// IssueMachineToken returns a new opaque access token.
func (p *Provider) IssueMachineToken(t MachineToken) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.machine.tokens == nil {
		p.machine.tokens = map[string]MachineToken{}
	}
	token := "machine_" + randomHex()
	p.machine.tokens[token] = t
	return token
}

// RevokeMachineToken makes the provider forget a token.
func (p *Provider) RevokeMachineToken(token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.machine.tokens, token)
}

// SetIntrospectionFaults replaces the active faults of introspection.
func (p *Provider) SetIntrospectionFaults(f IntrospectionFaults) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.machine.faults = f
}

// IntrospectionHits is how many requests reached the introspection endpoint.
func (p *Provider) IntrospectionHits() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.machine.hits
}

// describe adds what the provider says about introspection.
func (f IntrospectionFaults) describe(doc map[string]any, issuer string) {
	if f.Missing {
		return
	}
	doc["introspection_endpoint"] = issuer + "/introspect"
	if f.Methods != nil {
		doc["introspection_endpoint_auth_methods_supported"] = f.Methods
	}
}

// introspect answers RFC 7662 questions of the authenticated client. A
// client secret has to come by a method the metadata lists.
func (p *Provider) introspect(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.machine.hits++
	faults := p.machine.faults
	if faults.Status != 0 {
		http.Error(w, "introspection fails", faults.Status)
		return
	}
	if faults.Body != "" {
		_, _ = w.Write([]byte(faults.Body))
		return
	}
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.PostFormValue("token") == "" {
		oauthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if !p.mayIntrospect(r) {
		oauthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	t, ok := p.machine.tokens[r.PostFormValue("token")]
	if !ok || !p.now().Before(t.Expires) {
		writeJSON(w, http.StatusOK, map[string]any{"active": false})
		return
	}
	answer := map[string]any{
		"active": true, "iss": p.URL, "sub": t.Subject, "aud": t.Audience,
		"exp": t.Expires.Unix(), "token_type": "Bearer",
	}
	if len(t.Audience) == 1 {
		answer["aud"] = t.Audience[0]
	}
	maps.Copy(answer, t.Extra)
	maps.DeleteFunc(answer, func(_ string, v any) bool { return v == nil })
	writeJSON(w, http.StatusOK, answer)
}

// mayIntrospect authenticates the client. The caller holds p.mu.
func (p *Provider) mayIntrospect(r *http.Request) bool {
	if p.strict != nil {
		return p.checkClient(r) == nil
	}
	method := "client_secret_post"
	if _, _, ok := r.BasicAuth(); ok {
		method = "client_secret_basic"
	}
	if m := p.machine.faults.Methods; len(m) > 0 && !slices.Contains(m, method) {
		return false
	}
	if only := p.machine.faults.Registered; only != "" && only != method {
		return false
	}
	id, secret := clientAuth(r)
	return id == p.ClientID && (p.clientSecret == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(p.clientSecret)) == 1)
}

// clientAuth reads the client credentials from HTTP Basic or the form.
func clientAuth(r *http.Request) (id, secret string) {
	if user, pass, ok := r.BasicAuth(); ok {
		// RFC 6749 section 2.3.1: both are form-encoded inside Basic.
		if u, err := url.QueryUnescape(user); err == nil {
			user = u
		}
		if s, err := url.QueryUnescape(pass); err == nil {
			pass = s
		}
		return user, pass
	}
	return r.PostFormValue("client_id"), r.PostFormValue("client_secret")
}
