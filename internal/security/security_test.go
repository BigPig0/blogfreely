package security

import (
	"strings"
	"testing"
	"time"
)

func TestPasswordHashAndVerify(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$") {
		t.Fatalf("hash = %q", hash)
	}
	if !VerifyPassword(hash, "correct horse battery staple") {
		t.Fatal("correct password was rejected")
	}
	if VerifyPassword(hash, "wrong") {
		t.Fatal("wrong password was accepted")
	}
	if VerifyPassword("not-a-hash", "anything") {
		t.Fatal("malformed hash was accepted")
	}
	other, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if hash == other {
		t.Fatal("hashes are not salted")
	}
}

func TestRandomTokenAndHash(t *testing.T) {
	a, err := RandomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	b, err := RandomToken(32)
	if err != nil {
		t.Fatal(err)
	}
	if a == b || len(a) < 32 {
		t.Fatalf("tokens = %q %q", a, b)
	}
	if TokenHash(a) == TokenHash(b) {
		t.Fatal("token hashes collide")
	}
	if len(TokenHash(a)) != 64 {
		t.Fatalf("hash length = %d", len(TokenHash(a)))
	}
}

func TestRateLimiter(t *testing.T) {
	limiter := NewRateLimiter()
	for i := 0; i < 3; i++ {
		if !limiter.Allow("key", 3, time.Minute) {
			t.Fatalf("request %d was blocked", i)
		}
	}
	if limiter.Allow("key", 3, time.Minute) {
		t.Fatal("limit was not enforced")
	}
	if !limiter.Allow("other", 3, time.Minute) {
		t.Fatal("unrelated key was blocked")
	}
	limiter.Reset("key")
	if !limiter.Allow("key", 3, time.Minute) {
		t.Fatal("reset did not clear the window")
	}
}
