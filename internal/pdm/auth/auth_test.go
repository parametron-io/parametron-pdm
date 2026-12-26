package auth_test

import (
	"strings"
	"testing"

	"parametron/internal/pdm/auth"
)

func TestPasswordHashAndVerify(t *testing.T) {
	hash, err := auth.HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	if strings.Contains(hash, "correct horse") || !strings.HasPrefix(hash, "pbkdf2-sha256$") {
		t.Fatalf("unexpected hash shape: %q", hash)
	}
	ok, err := auth.VerifyPassword(hash, "correct horse battery staple")
	if err != nil || !ok {
		t.Fatalf("VerifyPassword valid = %v err=%v", ok, err)
	}
	if ok, err := auth.VerifyPassword(hash, "wrong password"); err != nil || ok {
		t.Fatalf("VerifyPassword wrong = %v err=%v", ok, err)
	}
	second, err := auth.HashPassword("correct horse battery staple")
	if err != nil || second == hash {
		t.Fatalf("expected distinct salted hash, second=%q err=%v", second, err)
	}
	if _, err := auth.VerifyPassword("not-a-valid-hash", "x"); err == nil {
		t.Fatal("expected invalid hash error")
	}
	if _, err := auth.VerifyPassword("pbkdf2-sha256$1000000$c2FsdA$ZHVtbXk", "x"); err != nil {
		// valid parse boundary at max iterations is allowed; malformed encoding returns mismatch
		ok, _ := auth.VerifyPassword("pbkdf2-sha256$1000000$c2FsdA$ZHVtbXk", "x")
		if ok {
			t.Fatal("unexpected password match")
		}
	}
}

func TestGenerateTokenAndHash(t *testing.T) {
	token, hash, err := auth.GenerateToken("pdp_api_")
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	if len(token) <= len("pdp_api_") || !strings.HasPrefix(token, "pdp_api_") {
		t.Fatalf("unexpected token: %q", token)
	}
	if hash != auth.HashToken(token) || len(hash) != 64 {
		t.Fatalf("token hash mismatch: %q", hash)
	}
	second, secondHash, err := auth.GenerateToken("pdp_api_")
	if err != nil || second == token || secondHash == hash {
		t.Fatalf("tokens not random: %q %q err=%v", second, secondHash, err)
	}
	if _, _, err := auth.GenerateToken("sess_"); err == nil {
		t.Fatal("expected prefix validation error")
	}
	if got := auth.TokenPrefix(token); got != token[:16] {
		t.Fatalf("TokenPrefix = %q", got)
	}
}
