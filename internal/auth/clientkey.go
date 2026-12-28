package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
)

// keyAlgorithm is what client assertions and DPoP proofs are signed with,
// always with an Ed25519 key.
const keyAlgorithm = "EdDSA"

// ClientKey is the private key this service proves itself to the identity
// provider with, in place of a client secret. Using one turns the strict
// mode on (docs/spec/07-http.md).
type ClientKey struct{ key signingKey }

// ReadClientKeyFile reads an Ed25519 private key in PKCS #8 PEM, as
// `openssl genpkey -algorithm ed25519` and `symbolon keygen app` write it.
// No error quotes the file's content.
func ReadClientKeyFile(path string) (*ClientKey, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: the path comes from the operator's configuration
	if err != nil {
		return nil, fmt.Errorf("auth: read client key file: %w", err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("auth: client key file %s is not a PKCS #8 PEM private key", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("auth: client key file %s does not parse as a PKCS #8 private key", path)
	}
	private, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("auth: client key file %s holds another kind of key; it must be Ed25519", path)
	}
	return &ClientKey{signingKey{private}}, nil
}

// PublicJWK is the public half as a JSON Web Key on one line: what is
// registered at the identity provider.
func (k *ClientKey) PublicJWK() string {
	return fmt.Sprintf(`{"kty":"OKP","crv":"Ed25519","x":%q,"alg":%q,"use":"sig","kid":%q}`,
		k.key.public(), keyAlgorithm, k.key.id())
}

// signingKey signs compact JWTs with EdDSA.
type signingKey struct{ private ed25519.PrivateKey }

func newSigningKey() (signingKey, error) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return signingKey{}, fmt.Errorf("auth: generate a key: %w", err)
	}
	return signingKey{private}, nil
}

// public is the public half in base64url: the "x" of its JSON Web Key.
func (k signingKey) public() string {
	public, _ := k.private.Public().(ed25519.PublicKey)
	return b64.EncodeToString(public)
}

// jwk is the public half with the members RFC 8037 requires and no other.
func (k signingKey) jwk() map[string]string {
	return map[string]string{"kty": "OKP", "crv": "Ed25519", "x": k.public()}
}

// id is the key's RFC 7638 thumbprint: the hash of the required members in
// lexical order.
func (k signingKey) id() string {
	sum := sha256.Sum256(fmt.Appendf(nil, `{"crv":"Ed25519","kty":"OKP","x":%q}`, k.public()))
	return b64.EncodeToString(sum[:])
}

// sign returns the claims as a compact JWT. header is what it says besides
// the algorithm.
func (k signingKey) sign(header, claims map[string]any) (string, error) {
	full := map[string]any{"alg": keyAlgorithm}
	for name, value := range header {
		full[name] = value
	}
	head, err1 := json.Marshal(full)
	body, err2 := json.Marshal(claims)
	if err := errors.Join(err1, err2); err != nil {
		return "", fmt.Errorf("auth: encode a JWT: %w", err)
	}
	signed := b64.EncodeToString(head) + "." + b64.EncodeToString(body)
	return signed + "." + b64.EncodeToString(ed25519.Sign(k.private, []byte(signed))), nil
}
