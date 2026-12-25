package objstore

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestPresignerSignVerifyExpiryAndBinding(t *testing.T) {
	presigner := NewPresigner([]byte("0123456789abcdef0123456789abcdef"), 10*time.Minute)
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	digest := digestOf("payload")

	expires, signature := presigner.Sign("GET", digest, at)
	if err := presigner.Verify("GET", digest, strconv.FormatInt(expires, 10), signature, at); err != nil {
		t.Fatalf("Verify valid: %v", err)
	}
	if err := presigner.Verify("PUT", digest, strconv.FormatInt(expires, 10), signature, at); !errors.Is(err, ErrPresignInvalid) {
		t.Fatalf("method binding err = %v, want ErrPresignInvalid", err)
	}
	if err := presigner.Verify("GET", digest, strconv.FormatInt(expires, 10), signature+"00", at); !errors.Is(err, ErrPresignInvalid) {
		t.Fatalf("tampered signature err = %v, want ErrPresignInvalid", err)
	}
	if err := presigner.Verify("GET", digest, strconv.FormatInt(expires, 10), signature, at.Add(11*time.Minute)); !errors.Is(err, ErrPresignExpired) {
		t.Fatalf("expired err = %v, want ErrPresignExpired", err)
	}
	if err := presigner.Verify("GET", digest, "not-a-number", signature, at); !errors.Is(err, ErrPresignInvalid) {
		t.Fatalf("malformed expiry err = %v, want ErrPresignInvalid", err)
	}
}

func TestLoadOrCreateKeyCreatesRestrictedKeyAndReusesIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "presign.key")
	first, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatalf("LoadOrCreateKey: %v", err)
	}
	if len(first) != 32 {
		t.Fatalf("key length = %d, want 32", len(first))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key mode = %v, want 0600", info.Mode().Perm())
	}
	second, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatalf("second LoadOrCreateKey: %v", err)
	}
	if string(first) != string(second) {
		t.Fatal("key was regenerated instead of reused")
	}
}
