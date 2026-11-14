package fakeoidc

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"sync"
)

const keyID = "fakeoidc-1"

// signingKey is generated once per test binary: RSA key generation is slow
// under the race detector and the key protects nothing.
var signingKey = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
})

func b64(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

// signJWT returns a compact RS256 JWT over the claims. With corrupt set the
// signature does not verify.
func signJWT(claims map[string]any, corrupt bool) (string, error) {
	key, err := signingKey()
	if err != nil {
		return "", err
	}
	header, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": keyID})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signed := b64(header) + "." + b64(payload)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	if corrupt {
		sig[len(sig)/2] ^= 0xff
	}
	return signed + "." + b64(sig), nil
}

// jwks is the JSON Web Key Set holding the public half of the signing key.
func jwks() map[string]any {
	key, err := signingKey()
	if err != nil {
		return map[string]any{"keys": []any{}}
	}
	return map[string]any{"keys": []any{map[string]string{
		"kty": "RSA",
		"alg": "RS256",
		"use": "sig",
		"kid": keyID,
		"n":   b64(key.N.Bytes()),
		"e":   b64(big.NewInt(int64(key.E)).Bytes()),
	}}}
}
