package auth

import (
	"crypto/sha256"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	dpopScheme  = "DPoP" // the proof's header and the token's type
	nonceHeader = "DPoP-Nonce"
	useNonce    = "use_dpop_nonce"
)

// prover adds a fresh DPoP proof (RFC 9449) to every request, and names the
// access token in it when the request carries one. It serves the requests of
// one sign-in, one after the other, and is not safe for concurrent use.
type prover struct {
	key  signingKey
	now  func() time.Time
	base http.RoundTripper // http.DefaultTransport when nil
	// nonces holds the last nonce each address supplied: the provider's
	// endpoints need not share them.
	nonces map[string]string
}

// RoundTrip sends the request with a proof. One without a body that is
// refused for want of a nonce is sent once more with the nonce that came
// along; one with a body is left to the caller, who may have to renew it.
func (p *prover) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := p.send(r)
	if err != nil || r.Body != nil || resp.StatusCode != http.StatusUnauthorized || resp.Header.Get(nonceHeader) == "" ||
		!strings.Contains(strings.Join(resp.Header.Values("WWW-Authenticate"), ","), useNonce) {
		return resp, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxFormBytes)) // so that the connection can be reused
	_ = resp.Body.Close()
	return p.send(r)
}

func (p *prover) send(r *http.Request) (*http.Response, error) {
	target := *r.URL
	target.RawQuery, target.Fragment = "", ""
	address := target.String()
	proof, err := p.proof(r, address)
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close() // a RoundTripper closes it, whatever happens
		}
		return nil, err
	}
	r = r.Clone(r.Context()) // a RoundTripper must not change what it was given
	r.Header.Set(dpopScheme, proof)
	base := p.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	if nonce := resp.Header.Get(nonceHeader); nonce != "" {
		p.nonces[address] = nonce
	}
	return resp, nil
}

func (p *prover) proof(r *http.Request, address string) (string, error) {
	id, err := randomToken()
	if err != nil {
		return "", err
	}
	claims := map[string]any{"jti": id, "htm": r.Method, "htu": address, "iat": p.now().Unix()}
	if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), dpopScheme+" "); ok {
		sum := sha256.Sum256([]byte(token))
		claims["ath"] = b64.EncodeToString(sum[:])
	}
	if nonce := p.nonces[address]; nonce != "" {
		claims["nonce"] = nonce
	}
	return p.key.sign(map[string]any{"typ": "dpop+jwt", "jwk": p.key.jwk()}, claims)
}
