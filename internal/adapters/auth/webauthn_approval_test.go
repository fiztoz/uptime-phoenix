package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/fiztoz/uptime-phoenix/internal/core/domain"
	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// softPasskey is a software ES256 authenticator for approval tests.
type softPasskey struct {
	key *ecdsa.PrivateKey
	id  []byte
}

func newSoftPasskey(t *testing.T) softPasskey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}
	return softPasskey{key: key, id: id}
}

// coseKey hand-encodes the COSE EC2 public key {1:2, 3:-7, -1:1, -2:x, -3:y}.
func (p softPasskey) coseKey(t *testing.T) []byte {
	t.Helper()
	point, err := p.key.PublicKey.Bytes()
	if err != nil || len(point) != 65 {
		t.Fatalf("encode public key: %v", err)
	}
	out := []byte{0xa5, 0x01, 0x02, 0x03, 0x26, 0x20, 0x01, 0x21, 0x58, 0x20}
	out = append(out, point[1:33]...)
	out = append(out, 0x22, 0x58, 0x20)
	return append(out, point[33:]...)
}

func (p softPasskey) user(t *testing.T) ports.WebAuthnUser {
	return ports.WebAuthnUser{ID: 9, Username: "owner", DisplayName: "owner", Credentials: []*domain.WebAuthnCredential{{
		ID: 1, UserID: 9, CredentialID: p.id, PublicKey: p.coseKey(t), Flags: 0x05, FlagsKnown: true,
	}}}
}

// assert signs an approval answer for challenge with the given flags.
func (p softPasskey) assert(t *testing.T, challenge string, flags byte, counter uint32) []byte {
	t.Helper()
	rpHash := sha256.Sum256([]byte("localhost"))
	authData := append(rpHash[:], flags)
	authData = binary.BigEndian.AppendUint32(authData, counter)
	clientData, err := json.Marshal(map[string]any{
		"type": "webauthn.get", "challenge": challenge, "origin": "http://localhost:3000", "crossOrigin": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	clientHash := sha256.Sum256(clientData)
	signed := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, p.key, signed[:])
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{
		"id": b64(p.id), "rawId": b64(p.id), "type": "public-key",
		"response": map[string]string{
			"clientDataJSON": b64(clientData), "authenticatorData": b64(authData), "signature": b64(sig),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestWebAuthnProvider_Approval(t *testing.T) {
	p := newTestProvider(t)
	key := newSoftPasskey(t)
	user := key.user(t)
	const verified = 0x05 // user present and user verified

	options, challenge, err := p.BeginApproval(user)
	if err != nil {
		t.Fatal(err)
	}
	var opts struct {
		PublicKey struct {
			Challenge        string `json:"challenge"`
			UserVerification string `json:"userVerification"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(options, &opts); err != nil {
		t.Fatal(err)
	}
	if challenge == "" || opts.PublicKey.Challenge != challenge || opts.PublicKey.UserVerification != "required" {
		t.Fatalf("approval options must embed the returned challenge and require user verification: %s", options)
	}

	t.Run("verified answer", func(t *testing.T) {
		answer := key.assert(t, challenge, verified, 1)
		claimed, err := p.ApprovalChallenge(answer)
		if err != nil || claimed != challenge {
			t.Fatalf("claimed challenge %q, err %v", claimed, err)
		}
		cred, err := p.FinishApproval(user, challenge, answer)
		if err != nil {
			t.Fatal(err)
		}
		if string(cred.CredentialID) != string(key.id) || cred.SignCount != 1 {
			t.Fatalf("unexpected credential %+v", cred)
		}
	})
	t.Run("presence without verification", func(t *testing.T) {
		if _, err := p.FinishApproval(user, challenge, key.assert(t, challenge, 0x01, 2)); err == nil {
			t.Fatal("approval accepted an answer without user verification")
		}
	})
	t.Run("answer to another challenge", func(t *testing.T) {
		_, other, err := p.BeginApproval(user)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.FinishApproval(user, challenge, key.assert(t, other, verified, 3)); err == nil {
			t.Fatal("approval accepted an answer to a different challenge")
		}
	})
	t.Run("another key", func(t *testing.T) {
		stranger := newSoftPasskey(t)
		stranger.id = key.id
		if _, err := p.FinishApproval(user, challenge, stranger.assert(t, challenge, verified, 4)); err == nil {
			t.Fatal("approval accepted a signature from another key")
		}
	})
	t.Run("malformed", func(t *testing.T) {
		if _, err := p.ApprovalChallenge([]byte(`{}`)); err == nil {
			t.Fatal("malformed answer yielded a challenge")
		}
		if _, err := p.FinishApproval(user, "", key.assert(t, challenge, verified, 5)); err == nil {
			t.Fatal("empty stored challenge accepted")
		}
	})
}
