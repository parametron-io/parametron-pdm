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

func TestPresignerPutSizeBinding(t *testing.T) {
	presigner := NewPresigner([]byte("0123456789abcdef0123456789abcdef"), 10*time.Minute)
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	digest := digestOf("sized-payload")

	for _, size := range []int64{0, 12345} {
		expires, signature := presigner.SignPut(digest, size, at)
		sizeRaw := strconv.FormatInt(size, 10)
		expiresRaw := strconv.FormatInt(expires, 10)
		gotSize, err := presigner.VerifyPut(digest, sizeRaw, expiresRaw, signature, at)
		if err != nil || gotSize != size {
			t.Fatalf("VerifyPut(%d) = %d, %v", size, gotSize, err)
		}
		if _, err := presigner.VerifyPut(digest, strconv.FormatInt(size+1, 10), expiresRaw, signature, at); !errors.Is(err, ErrPresignInvalid) {
			t.Fatalf("tampered size err = %v, want ErrPresignInvalid", err)
		}
		if _, err := presigner.VerifyPut(digest, "", expiresRaw, signature, at); !errors.Is(err, ErrPresignInvalid) {
			t.Fatalf("missing size err = %v, want ErrPresignInvalid", err)
		}
		if _, err := presigner.VerifyPut(digest, "-1", expiresRaw, signature, at); !errors.Is(err, ErrPresignInvalid) {
			t.Fatalf("negative size err = %v, want ErrPresignInvalid", err)
		}
		if _, err := presigner.VerifyPut(digest, "+"+sizeRaw, expiresRaw, signature, at); !errors.Is(err, ErrPresignInvalid) {
			t.Fatalf("non-canonical size err = %v, want ErrPresignInvalid", err)
		}
		if _, err := presigner.VerifyPut(digest, "0"+sizeRaw, expiresRaw, signature, at); !errors.Is(err, ErrPresignInvalid) {
			t.Fatalf("leading-zero size err = %v, want ErrPresignInvalid", err)
		}
		if _, err := presigner.VerifyPut(digest, sizeRaw, expiresRaw, signature, at.Add(11*time.Minute)); !errors.Is(err, ErrPresignExpired) {
			t.Fatalf("expired put err = %v, want ErrPresignExpired", err)
		}
	}

	// Unsized PUT and GET signatures must not satisfy VerifyPut.
	oldExpires, oldPutSig := presigner.Sign("PUT", digest, at)
	if _, err := presigner.VerifyPut(digest, "10", strconv.FormatInt(oldExpires, 10), oldPutSig, at); !errors.Is(err, ErrPresignInvalid) {
		t.Fatalf("unsized PUT sig err = %v, want ErrPresignInvalid", err)
	}
	getExpires, getSig := presigner.Sign("GET", digest, at)
	if _, err := presigner.VerifyPut(digest, "10", strconv.FormatInt(getExpires, 10), getSig, at); !errors.Is(err, ErrPresignInvalid) {
		t.Fatalf("GET sig err = %v, want ErrPresignInvalid", err)
	}
	if _, _, err := presigner.PresignedPutURL(digest, -1, at); err == nil {
		t.Fatal("expected error for negative size in PresignedPutURL")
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
