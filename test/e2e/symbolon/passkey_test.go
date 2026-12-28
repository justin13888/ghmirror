//go:build e2e_symbolon && unix

package symbolon

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"slices"
	"testing"
)

// passkey is a WebAuthn authenticator with one ES256 credential: as much of
// one as symbolon needs to let somebody in.
type passkey struct {
	key    *ecdsa.PrivateKey
	id     []byte
	handle string // the account's ID, as the relying party encoded it
}

func b64(data []byte) string { return base64.RawURLEncoding.EncodeToString(data) }

func newPasskey(t *testing.T) *passkey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}
	return &passkey{key: key, id: id}
}

// Flags of the authenticator data (WebAuthn section 6.1).
const (
	userPresent  = 0x01
	userVerified = 0x04
	hasKey       = 0x40
)

// authData starts the authenticator data: no signature counter.
func authData(flags byte) []byte {
	rp := sha256.Sum256([]byte(rpID))
	return append(rp[:], flags, 0, 0, 0, 0)
}

func clientData(t *testing.T, kind, challenge, origin string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"type": kind, "challenge": challenge, "origin": origin, "crossOrigin": false})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// credential is what navigator.credentials returns, as JSON.
func (p *passkey) credential(response map[string]any) map[string]any {
	return map[string]any{
		"id": b64(p.id), "rawId": b64(p.id), "type": "public-key",
		"response": response, "clientExtensionResults": map[string]any{},
	}
}

// create answers a registration prompt on a page of origin.
func (p *passkey) create(t *testing.T, origin string, options json.RawMessage) map[string]any {
	t.Helper()
	var asked struct {
		Challenge string `json:"challenge"`
		User      struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(options, &asked); err != nil {
		t.Fatal(err)
	}
	p.handle = asked.User.ID
	point, err := p.key.PublicKey.Bytes() // 4, x, y
	if err != nil {
		t.Fatal(err)
	}
	// CBOR by hand: the public key {1: 2, 3: -7, -1: 1, -2: x, -3: y}.
	public := slices.Concat([]byte{0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 32}, point[1:33], []byte{0x22, 0x58, 32}, point[33:])
	data := slices.Concat(authData(userPresent|userVerified|hasKey), make([]byte, 16), []byte{0, byte(len(p.id))}, p.id, public)
	// {"fmt": "none", "attStmt": {}, "authData": data}
	attestation := slices.Concat([]byte{0xa3, 0x63}, []byte("fmt"), []byte{0x64}, []byte("none"),
		[]byte{0x67}, []byte("attStmt"), []byte{0xa0}, []byte{0x68}, []byte("authData"), []byte{0x58, byte(len(data))}, data)
	return p.credential(map[string]any{
		"clientDataJSON": b64(clientData(t, "webauthn.create", asked.Challenge, origin)), "attestationObject": b64(attestation),
	})
}

// get answers a sign-in prompt on a page of origin.
func (p *passkey) get(t *testing.T, origin string, options json.RawMessage) map[string]any {
	t.Helper()
	var asked struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(options, &asked); err != nil {
		t.Fatal(err)
	}
	data, client := authData(userPresent|userVerified), clientData(t, "webauthn.get", asked.Challenge, origin)
	hash := sha256.Sum256(client)
	digest := sha256.Sum256(slices.Concat(data, hash[:]))
	signature, err := ecdsa.SignASN1(rand.Reader, p.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return p.credential(map[string]any{
		"clientDataJSON": b64(client), "authenticatorData": b64(data), "signature": b64(signature), "userHandle": p.handle,
	})
}
