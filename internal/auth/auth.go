// Package auth signs readers in: the OIDC authorization-code flow with PKCE
// for browsers, a signed session cookie, and stateless clone credentials or
// the provider's machine tokens for git over HTTP Basic (docs/spec.md
// section 7).
package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/justin13888/ghmirror/internal/clock"
	"github.com/justin13888/ghmirror/internal/obs"
)

// The routes Handler serves.
const (
	LoginPath      = "/auth/login"
	CallbackPath   = "/auth/callback"
	LogoutPath     = "/auth/logout"
	CredentialPath = "/auth/credential" //nolint:gosec // G101: a route, not a credential
)

const (
	// minKeyLen is the shortest HMAC key accepted.
	minKeyLen = 32
	// discoveryRetry is how long a failed discovery is remembered before a
	// request may try again.
	discoveryRetry = 5 * time.Second
	defaultTimeout = 15 * time.Second
)

// Options configures an Auth.
type Options struct {
	// PublicURL is the external base URL, without a trailing slash. With an
	// https URL the cookies get the __Host- prefix and Secure; with http
	// (local use) they get neither.
	PublicURL string
	// Issuer is the OpenID Connect issuer URL.
	Issuer string
	// ClientID is the OAuth client ID.
	ClientID string
	// ClientSecret or ClientKey proves this service to the provider;
	// exactly one is set. A key turns the strict mode on, for providers
	// that enforce FAPI 2.0.
	ClientSecret string
	ClientKey    *ClientKey
	// MachineAudience turns machine tokens on (introspect.go): access tokens
	// the issuer made for this audience work as a git password. Empty: none
	// does.
	MachineAudience string
	// Key is the HMAC key (datadir.Layout.SessionKey), at least 32 bytes.
	Key []byte
	// Clock is the wall clock when nil.
	Clock   clock.Clock
	Logger  *slog.Logger
	Metrics *obs.Metrics
	// HTTPClient talks to the identity provider; one with a 15s timeout
	// when nil.
	HTTPClient *http.Client
}

// maxConcurrentExchanges is how many token exchanges with the identity
// provider run at once; further callbacks wait their turn.
const maxConcurrentExchanges = 4

// Auth authenticates browsers and git clients.
type Auth struct {
	publicURL *url.URL
	origin    string
	secure    bool
	issuer    string
	clientID  string
	secret    string
	key       *ClientKey // nil with a secret
	signer    signer
	clock     clock.Clock
	log       *slog.Logger
	metrics   *obs.Metrics
	client    *http.Client
	limiter   *limiter
	// exchangeSlots bounds concurrent token exchanges with the provider,
	// and pushed sign-in requests.
	exchangeSlots chan struct{}
	machine       *machineTokens // nil without a MachineAudience
	pages         *pages

	mu           sync.Mutex
	provider     *oidcProvider
	lastFailure  time.Time
	lastDiscover error
}

// oidcProvider is what discovery yields.
type oidcProvider struct {
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	// provider knows the userinfo endpoint, when the issuer has one.
	provider *oidc.Provider
	// strict is what the strict mode needs to know; zero without it.
	strict strictMetadata
}

func parseBaseURL(name, raw string) (*url.URL, error) {
	if raw == "" {
		return nil, fmt.Errorf("auth: %s is required", name)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("auth: %s must be an http(s) URL without credentials, query or fragment", name)
	}
	return u, nil
}

// New validates the options. It does not contact the identity provider:
// discovery happens on the first sign-in, or when Discover is called, so an
// identity provider outage at startup stops neither mirroring nor readers
// who are already signed in.
func New(opts Options) (*Auth, error) {
	public, err := parseBaseURL("the public URL", strings.TrimSuffix(opts.PublicURL, "/"))
	if err != nil {
		return nil, err
	}
	if strings.Trim(public.Path, "/") != "" {
		return nil, errors.New("auth: the public URL must not have a path: cookies are scoped to the host")
	}
	if _, err := parseBaseURL("the OIDC issuer", opts.Issuer); err != nil {
		return nil, err
	}
	if opts.ClientID == "" {
		return nil, errors.New("auth: the OIDC client ID is required")
	}
	if (opts.ClientSecret == "") == (opts.ClientKey == nil) {
		return nil, errors.New("auth: exactly one of the OIDC client secret and the client key is required")
	}
	if len(opts.Key) < minKeyLen {
		return nil, fmt.Errorf("auth: the session key has %d bytes, need at least %d", len(opts.Key), minKeyLen)
	}
	a := &Auth{
		publicURL: public,
		origin:    public.Scheme + "://" + public.Host,
		secure:    public.Scheme == "https",
		issuer:    opts.Issuer,
		clientID:  opts.ClientID,
		secret:    opts.ClientSecret,
		key:       opts.ClientKey,
		signer:    signer{key: append([]byte(nil), opts.Key...)},
		clock:     opts.Clock,
		log:       opts.Logger,
		metrics:   opts.Metrics,
		client:    opts.HTTPClient,
	}
	if a.clock == nil {
		a.clock = clock.System{}
	}
	if a.log == nil {
		a.log = obs.Discard()
	}
	if a.metrics == nil {
		a.metrics = obs.NewMetrics()
	}
	if a.client == nil {
		a.client = &http.Client{Timeout: defaultTimeout}
	}
	a.limiter = newLimiter(a.clock)
	a.exchangeSlots = make(chan struct{}, maxConcurrentExchanges)
	a.machine = newMachineTokens(opts.MachineAudience)
	if a.pages, err = loadPages(a.log); err != nil {
		return nil, err
	}
	if !a.secure {
		a.log.Warn("the public URL is plain http: session cookies are sent without Secure and the __Host- prefix; use https outside local testing")
	}
	return a, nil
}

// Discover fetches the issuer's OpenID Connect configuration now. Success
// is cached for the life of the process. With a client key, the error wraps
// ErrUnsupportedProvider when the provider answered but cannot work with it;
// with a MachineAudience, ErrNoIntrospection when it cannot be asked about
// machine tokens.
func (a *Auth) Discover(ctx context.Context) error {
	p, err := a.discover(ctx, true)
	if err != nil || a.machine == nil {
		return err
	}
	_, err = introspectionOf(p.provider, a.key != nil)
	return err
}

// discover returns the cached provider or runs discovery. Without force, a
// failure is remembered for discoveryRetry, so requests arriving while the
// identity provider is down do not each wait for it.
func (a *Auth) discover(ctx context.Context, force bool) (*oidcProvider, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.provider != nil {
		return a.provider, nil
	}
	now := a.clock.Now()
	if !force && a.lastDiscover != nil && now.Sub(a.lastFailure) < discoveryRetry && !now.Before(a.lastFailure) {
		return nil, a.lastDiscover
	}
	if !force {
		// Not on the caller's context: a client that asks to sign in and
		// hangs up must not make discovery fail for everyone behind it.
		// The HTTP client's own timeout bounds the call.
		ctx = context.WithoutCancel(ctx)
	}
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, a.client), a.issuer)
	var strict strictMetadata
	if err == nil && a.key != nil {
		strict, err = strictMetadataOf(p)
	}
	if err != nil {
		// Stamped after the attempt, so requests that queued behind a slow
		// provider share this failure instead of each waiting it out.
		a.lastFailure, a.lastDiscover = a.clock.Now(), fmt.Errorf("auth: OIDC discovery at %s: %w", a.issuer, err)
		return nil, a.lastDiscover
	}
	a.lastDiscover = nil
	endpoint := p.Endpoint()
	if a.key != nil {
		// The assertion is the proof. Left to detect the style, oauth2
		// would first try HTTP Basic with an empty password.
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	a.provider = &oidcProvider{
		strict:   strict,
		provider: p,
		oauth: oauth2.Config{
			ClientID:     a.clientID,
			ClientSecret: a.secret,
			Endpoint:     endpoint,
			RedirectURL:  a.origin + CallbackPath,
			Scopes:       []string{oidc.ScopeOpenID, "profile", "email"},
		},
		// The verifier checks signature, issuer, audience and expiry; the
		// nonce is compared by the callback.
		verifier: p.Verifier(&oidc.Config{ClientID: a.clientID, Now: a.clock.Now}),
	}
	return a.provider, nil
}

// Discovery is what an issuer's OpenID Connect configuration says about
// the endpoints a sign-in uses.
type Discovery struct {
	AuthorizationEndpoint string
	TokenEndpoint         string
	// PushEndpoint takes pushed authorization requests; empty without a
	// client key, which alone uses it.
	PushEndpoint string

	provider *oidc.Provider
}

// DiscoverIssuer fetches and validates the OpenID Connect configuration of
// an issuer, without needing an Auth: what `ghmirror check` runs. With strict
// it also has to offer what a client key needs. client is the HTTP client to
// use; one with a timeout when nil.
func DiscoverIssuer(ctx context.Context, issuer string, strict bool, client *http.Client) (Discovery, error) {
	if _, err := parseBaseURL("the OIDC issuer", issuer); err != nil {
		return Discovery{}, err
	}
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, client), issuer)
	if err != nil {
		return Discovery{}, fmt.Errorf("auth: OIDC discovery at %s: %w", issuer, err)
	}
	endpoint := p.Endpoint()
	if endpoint.AuthURL == "" || endpoint.TokenURL == "" {
		return Discovery{}, fmt.Errorf("auth: OIDC discovery at %s: the configuration names no authorization or token endpoint", issuer)
	}
	found := Discovery{AuthorizationEndpoint: endpoint.AuthURL, TokenEndpoint: endpoint.TokenURL, provider: p}
	if strict {
		m, err := strictMetadataOf(p)
		if err != nil {
			return Discovery{}, fmt.Errorf("auth: OIDC discovery at %s: %w", issuer, err)
		}
		found.PushEndpoint = m.PushEndpoint
	}
	return found, nil
}

// Identity is who a request was authenticated as.
type Identity struct {
	// Subject is the issuer's stable identifier of the user.
	Subject string
	// Name is for display; empty for requests authenticated by a clone
	// credential or a machine token.
	Name string
	// Expires is when the session or credential stops working.
	Expires time.Time
	// LogoutToken is the CSRF token the POST /auth/logout form must carry
	// in its "csrf" field; empty for credential-authenticated requests.
	LogoutToken string
}

type identityKey struct{}

// authed is what the middlewares put in the request context.
type authed struct {
	Identity
	// cookie is the session cookie value CSRF tokens are derived from.
	cookie string
}

func withAuthed(ctx context.Context, a authed) context.Context {
	obs.SetSubject(ctx, a.Subject)
	return context.WithValue(ctx, identityKey{}, a)
}

func authedFrom(ctx context.Context) (authed, bool) {
	a, ok := ctx.Value(identityKey{}).(authed)
	return a, ok
}

// IdentityFrom returns the identity RequireSession or RequireCredential
// established for the request.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	a, ok := authedFrom(ctx)
	return a.Identity, ok
}

// ReadSecretFile reads a secret such as the OIDC client secret from a file,
// without surrounding whitespace. An empty file is an error.
func ReadSecretFile(path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the operator's configuration
	if err != nil {
		return "", fmt.Errorf("auth: read secret file: %w", err)
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" {
		return "", fmt.Errorf("auth: secret file %s is empty", path)
	}
	return secret, nil
}
