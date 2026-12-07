package federation

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"testing"
)

// TestSignVerifyRequest round-trips a signed POST the same way the inbox
// handler verifies it.
func TestSignVerifyRequest(t *testing.T) {
	priv, pub, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	key, err := ParsePrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"type":"Follow","actor":"https://remote.example/users/alice"}`)
	req, err := http.NewRequest(http.MethodPost, "https://blog.example/api/collections/blog/inbox", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/activity+json")
	keyID := "https://blog.example/api/collections/blog#main-key"
	if err := SignRequest(req, body, keyID, key); err != nil {
		t.Fatal(err)
	}
	res, err := VerifyRequest(req, body, func(id string) (string, error) {
		if id != keyID {
			t.Fatalf("unexpected key id %q", id)
		}
		return pub, nil
	})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if res.ActorID != "https://blog.example/api/collections/blog" {
		t.Fatalf("actor id = %q", res.ActorID)
	}

	// A modified body must fail the Digest check.
	bad := append([]byte(nil), body...)
	bad[0] = '['
	if _, err := VerifyRequest(req, bad, func(string) (string, error) { return pub, nil }); err == nil {
		t.Fatal("tampered body verified")
	}
}

// TestParsePKCS8PrivateKey covers keys imported from WriteFreely, which are
// stored as PKCS#8 ("BEGIN PRIVATE KEY").
func TestParsePKCS8PrivateKey(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	parsed, err := ParsePrivateKey(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.Equal(key) {
		t.Fatal("parsed key differs")
	}
}
