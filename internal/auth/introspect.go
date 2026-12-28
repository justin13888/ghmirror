package auth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Machine tokens are access tokens of the identity provider used as the
// password of git's HTTP Basic, for clones nobody is there to sign in for.
// The provider is asked about each one (RFC 7662): it alone knows whether a
// token was revoked.

const (
	// introspectionTTL is how long an accepted token is not asked about
	// again: how late a revocation may take effect.
	introspectionTTL = time.Minute
	// maxIntrospections is how many questions the provider gets at once;
	// further ones wait. They have their own slots, so that guessed tokens
	// never hold up a sign-in.
	maxIntrospections = 4
	// introspectionTimeout bounds one request's wait for a slot and for the
	// answer together.
	introspectionTimeout = 15 * time.Second
	// maxMachineTokens bounds the accepted tokens remembered.
	maxMachineTokens       = 10000
	maxMachineTokenLen     = 8 << 10
	maxIntrospectionAnswer = 64 << 10
)

// Outcomes, the label values of ghmirror_token_introspections_total.
const (
	introspectionAccepted = "accepted"
	introspectionRefused  = "refused"
	introspectionError    = "error"
)

// ErrNoIntrospection is wrapped by the error of a discovery that worked but
// shows that the provider cannot be asked about machine tokens.
var ErrNoIntrospection = errors.New("the identity provider's metadata lacks what machine tokens need")

// errNoAnswer means that nobody could say whether a machine token is good.
var errNoAnswer = errors.New("auth: the identity provider did not say whether the token is valid")

// refusal is why a machine token is not accepted, in words for the log.
type refusal string

func (r refusal) Error() string { return "auth: machine token refused: " + string(r) }

// bearerToken is the syntax of an access token (RFC 6750 section 2.1). What
// does not have it is refused without asking.
var bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// machineTokens decides about machine tokens; nil in an Auth without an
// audience for them.
type machineTokens struct {
	audience string
	slots    chan struct{}

	mu sync.Mutex
	// accepted is keyed by the hash of the token: the token itself is not
	// kept.
	accepted map[[sha256.Size]byte]acceptedToken
	// method is how the provider last recognised this service, tried first.
	method string
}

type acceptedToken struct {
	Identity
	asked time.Time
}

func newMachineTokens(audience string) *machineTokens {
	if audience == "" {
		return nil
	}
	return &machineTokens{
		audience: audience,
		slots:    make(chan struct{}, maxIntrospections),
		accepted: map[[sha256.Size]byte]acceptedToken{},
	}
}

func (t acceptedToken) fresh(now time.Time) bool {
	return !now.Before(t.asked) && now.Sub(t.asked) < introspectionTTL && now.Before(t.Expires)
}

func (m *machineTokens) recall(key [sha256.Size]byte, now time.Time) (Identity, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.accepted[key]
	if !ok || !t.fresh(now) {
		return Identity{}, false
	}
	return t.Identity, true
}

func (m *machineTokens) remember(key [sha256.Size]byte, t acceptedToken, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.accepted) >= maxMachineTokens {
		for k, old := range m.accepted {
			if !old.fresh(now) {
				delete(m.accepted, k)
			}
		}
	}
	if len(m.accepted) < maxMachineTokens {
		m.accepted[key] = t
	}
}

// inOrder returns the methods with the one that last worked in front.
func (m *machineTokens) inOrder(methods []string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.Contains(methods, m.method) {
		return methods
	}
	others := slices.DeleteFunc(slices.Clone(methods), func(s string) bool { return s == m.method })
	return append([]string{m.method}, others...)
}

func (m *machineTokens) worked(method string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.method = method
}

// machineIdentity returns who a machine token belongs to. The error is a
// refusal when the token is not acceptable, and wraps errNoAnswer when that
// could not be established. Neither contains anything of the token.
func (a *Auth) machineIdentity(ctx context.Context, token string) (Identity, error) {
	m := a.machine
	if len(token) > maxMachineTokenLen || !bearerToken.MatchString(token) {
		return Identity{}, errMalformed
	}
	key := sha256.Sum256([]byte(token))
	if id, ok := m.recall(key, a.clock.Now()); ok {
		return id, nil
	}
	ctx, cancel := context.WithTimeout(ctx, introspectionTimeout)
	defer cancel()
	select {
	case m.slots <- struct{}{}:
		defer func() { <-m.slots }()
	case <-ctx.Done():
		return Identity{}, fmt.Errorf("%w: waiting to ask: %w", errNoAnswer, ctx.Err())
	}
	// Whoever held the slot may have asked about the same token: a job
	// matrix starts all its clones at once.
	asked := a.clock.Now()
	if id, ok := m.recall(key, asked); ok {
		return id, nil
	}
	answer, err := a.introspect(ctx, token)
	if err != nil {
		a.metrics.TokenIntrospections.WithLabelValues(introspectionError).Inc()
		return Identity{}, fmt.Errorf("%w: %w", errNoAnswer, err)
	}
	now := a.clock.Now()
	id, err := answer.identity(a.issuer, m.audience, now)
	if err != nil {
		a.metrics.TokenIntrospections.WithLabelValues(introspectionRefused).Inc()
		return Identity{}, err
	}
	a.metrics.TokenIntrospections.WithLabelValues(introspectionAccepted).Inc()
	m.remember(key, acceptedToken{Identity: id, asked: asked}, now)
	return id, nil
}

// audiences is "aud", which is one string or a list of them.
type audiences []string

func (l *audiences) UnmarshalJSON(data []byte) error {
	var one string
	if json.Unmarshal(data, &one) == nil {
		*l = audiences{one}
		return nil
	}
	return json.Unmarshal(data, (*[]string)(l))
}

// introspection is what the provider says about a token (RFC 7662 section
// 2.2).
type introspection struct {
	Active    *bool           `json:"active"`
	Subject   string          `json:"sub"`
	ClientID  string          `json:"client_id"`
	Audience  audiences       `json:"aud"`
	Issuer    string          `json:"iss"`
	Expires   float64         `json:"exp"`
	TokenType string          `json:"token_type"`
	Bound     json.RawMessage `json:"cnf"`
}

// identity is who the token belongs to, or a refusal. What the provider
// leaves out counts against the token: without an audience it may be meant
// for any service, and without an expiry it may work forever.
func (i introspection) identity(issuer, audience string, now time.Time) (Identity, error) {
	subject := i.Subject
	if subject == "" {
		// Some providers have no subject for a client acting for itself.
		subject = i.ClientID
	}
	switch {
	case !*i.Active:
		return Identity{}, refusal("the provider says it is not active")
	case !slices.Contains(i.Audience, audience):
		return Identity{}, refusal("it is not for the configured audience")
	case i.Issuer != "" && i.Issuer != issuer:
		return Identity{}, refusal("it is from another issuer")
	case i.Expires <= 0 || i.Expires >= 1<<53:
		return Identity{}, refusal("it has no usable expiry")
	case expired(int64(i.Expires), now):
		return Identity{}, errExpired
	case strings.EqualFold(i.TokenType, dpopScheme) || (len(i.Bound) > 0 && string(i.Bound) != "null"):
		// Basic has no room for the proof such a token must come with.
		return Identity{}, refusal("it is bound to a key")
	case !validSubject(subject):
		return Identity{}, refusal("its subject is missing or too long")
	}
	return Identity{Subject: subject, Expires: time.Unix(int64(i.Expires), 0).UTC()}, nil
}

// introspect asks the provider about a token. The metadata lists what the
// provider supports, not what it has registered for this client, so a 401 is
// followed by the next method, as sign-in does at the token endpoint.
func (a *Auth) introspect(ctx context.Context, token string) (introspection, error) {
	var answer introspection
	p, err := a.discover(ctx, false)
	if err != nil {
		return answer, err
	}
	endpoint, err := introspectionOf(p.provider, a.key != nil)
	if err != nil {
		return answer, err
	}
	for _, method := range a.machine.inOrder(endpoint.methods) {
		var status int
		answer, status, err = a.introspectWith(ctx, endpoint.url, method, token)
		if status == http.StatusOK {
			a.machine.worked(method)
		}
		if status != http.StatusUnauthorized {
			break
		}
	}
	return answer, err
}

// introspectWith asks once, proving who is asking by the given method. The
// status is 0 when there was no response.
func (a *Auth) introspectWith(ctx context.Context, endpoint, method, token string) (introspection, int, error) {
	var answer introspection
	form := url.Values{"token": {token}, "token_type_hint": {"access_token"}}
	switch method {
	case authKey:
		assertion, err := a.assertion()
		if err != nil {
			return answer, 0, err
		}
		form.Set("client_id", a.clientID)
		form.Set("client_assertion_type", assertionType)
		form.Set("client_assertion", assertion)
	case authPost:
		form.Set("client_id", a.clientID)
		form.Set("client_secret", a.secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return answer, 0, fmt.Errorf("auth: introspect a token: %w", err)
	}
	if method == authBasic {
		// RFC 6749 section 2.3.1: both are form-encoded inside Basic.
		req.SetBasicAuth(url.QueryEscape(a.clientID), url.QueryEscape(a.secret))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := a.withoutRedirects().Do(req)
	if err != nil {
		return answer, 0, fmt.Errorf("auth: introspect a token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return answer, resp.StatusCode, fmt.Errorf("auth: introspect a token: the identity provider answered %s", resp.Status)
	}
	// The decoder's error could quote the answer, so it is not repeated.
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxIntrospectionAnswer)).Decode(&answer); err != nil || answer.Active == nil {
		return answer, resp.StatusCode, errors.New("auth: introspect a token: the answer is not an introspection response")
	}
	return answer, resp.StatusCode, nil
}

// How this service proves itself at the introspection endpoint.
const (
	authBasic = "client_secret_basic"
	authPost  = "client_secret_post"
	authKey   = "private_key_jwt"
)

type introspectionEndpoint struct {
	url string
	// methods are the usable ones, never empty.
	methods []string
}

// introspectionOf reads from the provider's metadata where to ask about
// tokens and how to prove who is asking. Methods the metadata does not list
// for this endpoint are taken to be those of the token endpoint; where it
// lists none there either, every method is worth trying, Basic, the default
// of RFC 8414 section 2, first.
func introspectionOf(p *oidc.Provider, withKey bool) (introspectionEndpoint, error) {
	var m struct {
		URL          string   `json:"introspection_endpoint"`
		Methods      []string `json:"introspection_endpoint_auth_methods_supported"`
		TokenMethods []string `json:"token_endpoint_auth_methods_supported"`
	}
	if err := p.Claims(&m); err != nil {
		return introspectionEndpoint{}, fmt.Errorf("%w: it does not parse: %w", ErrNoIntrospection, err)
	}
	if m.URL == "" {
		return introspectionEndpoint{}, fmt.Errorf("%w: introspection_endpoint", ErrNoIntrospection)
	}
	if len(m.Methods) == 0 {
		m.Methods = m.TokenMethods
	}
	usable := []string{authBasic, authPost}
	if withKey {
		usable = []string{authKey}
	}
	methods := usable
	if len(m.Methods) > 0 {
		methods = slices.DeleteFunc(slices.Clone(usable), func(s string) bool { return !slices.Contains(m.Methods, s) })
	}
	if len(methods) == 0 {
		return introspectionEndpoint{}, fmt.Errorf("%w: %s in introspection_endpoint_auth_methods_supported",
			ErrNoIntrospection, strings.Join(usable, " or "))
	}
	return introspectionEndpoint{m.URL, methods}, nil
}

// IntrospectionEndpoint is where the issuer answers questions about machine
// tokens. The error wraps ErrNoIntrospection when this service, with a client
// key or with a secret, cannot ask there.
func (d Discovery) IntrospectionEndpoint(withKey bool) (string, error) {
	e, err := introspectionOf(d.provider, withKey)
	return e.url, err
}
