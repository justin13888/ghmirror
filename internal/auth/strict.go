package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// The strict mode, on with a ClientKey, is what a provider that enforces the
// FAPI 2.0 Security Profile asks of its clients: private_key_jwt (RFC 7523),
// pushed authorization requests (RFC 9126), DPoP (RFC 9449, dpop.go) and the
// issuer in the callback (RFC 9207).

const (
	assertionType = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
	assertionTTL  = time.Minute
	// maxPushAnswer bounds what is read of the answer to a pushed request.
	maxPushAnswer = 64 << 10
)

// ErrUnsupportedProvider is wrapped by the error of a discovery that worked
// but shows that the provider cannot sign anyone in with the client key.
var ErrUnsupportedProvider = errors.New("the identity provider's metadata lacks what a client key needs")

// strictMetadata is what the strict mode needs of a provider's metadata.
type strictMetadata struct {
	PushEndpoint   string   `json:"pushed_authorization_request_endpoint"`
	AuthMethods    []string `json:"token_endpoint_auth_methods_supported"`
	AssertionAlgs  []string `json:"token_endpoint_auth_signing_alg_values_supported"`
	ProofAlgs      []string `json:"dpop_signing_alg_values_supported"`
	ResponseIssuer bool     `json:"authorization_response_iss_parameter_supported"`
}

// strictMetadataOf reads the provider's metadata and names everything that
// is missing from it.
func strictMetadataOf(p *oidc.Provider) (strictMetadata, error) {
	var m strictMetadata
	if err := p.Claims(&m); err != nil {
		return m, fmt.Errorf("%w: it does not parse: %w", ErrUnsupportedProvider, err)
	}
	var missing []string
	need := func(ok bool, what string) {
		if !ok {
			missing = append(missing, what)
		}
	}
	need(m.PushEndpoint != "", "pushed_authorization_request_endpoint")
	need(slices.Contains(m.AuthMethods, "private_key_jwt"), "private_key_jwt in token_endpoint_auth_methods_supported")
	need(slices.Contains(m.AssertionAlgs, keyAlgorithm), keyAlgorithm+" in token_endpoint_auth_signing_alg_values_supported")
	need(slices.Contains(m.ProofAlgs, keyAlgorithm), keyAlgorithm+" in dpop_signing_alg_values_supported")
	need(m.ResponseIssuer, "authorization_response_iss_parameter_supported")
	if len(missing) > 0 {
		return m, fmt.Errorf("%w: %s", ErrUnsupportedProvider, strings.Join(missing, ", "))
	}
	return m, nil
}

// assertion proves this service to the provider, once.
func (a *Auth) assertion() (string, error) {
	id, err := randomToken()
	if err != nil {
		return "", err
	}
	now := a.clock.Now()
	return a.key.key.sign(map[string]any{"typ": "JWT", "kid": a.key.key.id()}, map[string]any{
		"iss": a.clientID, "sub": a.clientID,
		// The issuer alone, as a string: FAPI 2.0 section 5.3.2.1.
		"aud": a.issuer,
		"jti": id, "iat": now.Unix(), "exp": now.Add(assertionTTL).Unix(),
	})
}

// withoutRedirects is the HTTP client for requests that carry a proof: what
// they hold is for the endpoint the metadata names and no other.
func (a *Auth) withoutRedirects() *http.Client {
	client := *a.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

// push sends the sign-in request to the provider and returns the address
// for the browser, which holds only a reference to it.
func (a *Auth) push(ctx context.Context, p *oidcProvider, state, nonce, verifier string) (string, error) {
	request := p.oauth
	request.Endpoint.AuthURL = ""
	form, err := url.ParseQuery(strings.TrimPrefix(
		request.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), "?"))
	if err != nil {
		return "", fmt.Errorf("auth: encode the sign-in request: %w", err)
	}
	assertion, err := a.assertion()
	if err != nil {
		return "", err
	}
	form.Set("client_assertion_type", assertionType)
	form.Set("client_assertion", assertion)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.strict.PushEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("auth: push the sign-in request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := a.withoutRedirects().Do(req)
	if err != nil {
		return "", fmt.Errorf("auth: push the sign-in request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		RequestURI string `json:"request_uri"`
		Error      string `json:"error"`
	}
	// What does not parse has no request_uri, which is the error below.
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxPushAnswer)).Decode(&answer)
	if resp.StatusCode/100 != 2 || answer.RequestURI == "" {
		if !idpErrorCode.MatchString(answer.Error) {
			answer.Error = "no recognised error code"
		}
		return "", fmt.Errorf("auth: the identity provider refused the pushed sign-in request: %s, %s", resp.Status, answer.Error)
	}
	target, err := url.Parse(p.oauth.Endpoint.AuthURL)
	if err != nil {
		return "", fmt.Errorf("auth: the authorization endpoint: %w", err)
	}
	q := target.Query()
	q.Set("client_id", a.clientID)
	q.Set("request_uri", answer.RequestURI)
	target.RawQuery = q.Encode()
	return target.String(), nil
}

// errNotBound refuses a token that would work for whoever holds it.
var errNotBound = errors.New("auth: the access token is not bound to the DPoP key")

// redeemStrict exchanges the code with a DPoP key made for this sign-in.
// The returned context carries the HTTP client that proves the key, which
// every use of the access token needs.
func (a *Auth) redeemStrict(ctx context.Context, p *oidcProvider, code, verifier string) (context.Context, *oauth2.Token, error) {
	key, err := newSigningKey()
	if err != nil {
		return ctx, nil, err
	}
	client := a.withoutRedirects()
	proofs := &prover{key: key, now: a.clock.Now, base: client.Transport, nonces: map[string]string{}}
	client.Transport = proofs
	ctx = oidc.ClientContext(ctx, client)
	exchange := func() (*oauth2.Token, error) {
		// Each attempt has its own assertion: the provider takes one once.
		assertion, err := a.assertion()
		if err != nil {
			return nil, err
		}
		return p.oauth.Exchange(ctx, code, oauth2.VerifierOption(verifier),
			oauth2.SetAuthURLParam("client_assertion_type", assertionType),
			oauth2.SetAuthURLParam("client_assertion", assertion))
	}
	token, err := exchange()
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) && refused.ErrorCode == useNonce && refused.Response.Header.Get(nonceHeader) != "" {
		token, err = exchange()
	}
	if err != nil {
		return ctx, nil, err
	}
	if !strings.EqualFold(token.TokenType, dpopScheme) {
		return ctx, nil, errNotBound
	}
	token.TokenType = dpopScheme // as the prover looks for it
	return ctx, token, nil
}
