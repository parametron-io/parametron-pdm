package objstore

import (
	"errors"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"parametron/internal/pdm/keyring"
)

func TestPresignerKeyringRotationBackwardVerification(t *testing.T) {
	path := filepath.Join(t.TempDir(), "presign.key")
	before, err := keyring.LoadOrCreate(path)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	presignerBefore := NewPresignerFromKeyring(before, 10*time.Minute)
	digest := digestOf("rotation-object")
	at := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	oldExpires, oldSignature := presignerBefore.Sign("GET", digest, at)
	if err := presignerBefore.Verify("GET", digest, strconv.FormatInt(oldExpires, 10), oldSignature, at); err != nil {
		t.Fatalf("verify before rotation: %v", err)
	}
	oldURL, _, err := presignerBefore.PresignedURL("GET", digest, at)
	if err != nil {
		t.Fatalf("URL before rotation: %v", err)
	}
	rotation, err := keyring.RotateFile(path, at, "presign")
	if err != nil || rotation.CurrentKeyID == rotation.PreviousKeyID {
		t.Fatalf("RotateFile = %+v err=%v", rotation, err)
	}
	after, err := keyring.LoadExisting(path)
	if err != nil {
		t.Fatalf("LoadExisting rotated: %v", err)
	}
	presignerAfter := NewPresignerFromKeyring(after, 10*time.Minute)
	// Old URL/signature remains valid during rotation because previous keys are retained.
	if err := presignerAfter.Verify("GET", digest, strconv.FormatInt(oldExpires, 10), oldSignature, at); err != nil {
		t.Fatalf("old signature after rotation: %v", err)
	}
	// New signatures use the new active key.
	newExpires, newSignature := presignerAfter.Sign("GET", digest, at)
	if newSignature == oldSignature {
		t.Fatal("signature did not change after key rotation")
	}
	if err := presignerAfter.Verify("GET", digest, strconv.FormatInt(newExpires, 10), newSignature, at); err != nil {
		t.Fatalf("new signature verify: %v", err)
	}
	newURL, newExpiresAt, err := presignerAfter.PresignedURL("GET", digest, at)
	if err != nil || newURL == oldURL || !newExpiresAt.Equal(at.Add(10*time.Minute)) {
		t.Fatalf("new presigned URL %q expires=%v err=%v", newURL, newExpiresAt, err)
	}
	parsed, _ := url.Parse(newURL)
	if err := presignerAfter.Verify("GET", digest, parsed.Query().Get("expires"), parsed.Query().Get("signature"), at); err != nil {
		t.Fatalf("verify parsed new URL: %v", err)
	}
	if err := presignerAfter.Verify("GET", digest, strconv.FormatInt(oldExpires, 10), oldSignature+"00", at); !errors.Is(err, ErrPresignInvalid) {
		t.Fatalf("tampered signature err=%v", err)
	}
	// A keyring containing only the new key rejects old signatures.
	onlyNew := NewPresignerFromKeyring(keyring.NewSingle(rotation.CurrentKeyID, after.CurrentKey()), 10*time.Minute)
	if err := onlyNew.Verify("GET", digest, strconv.FormatInt(oldExpires, 10), oldSignature, at); !errors.Is(err, ErrPresignInvalid) {
		t.Fatalf("old signature with only new key err=%v", err)
	}
}
