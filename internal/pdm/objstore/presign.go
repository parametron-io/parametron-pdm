package objstore

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/keyring"
)

// DefaultPresignTTL is the default lifetime of local presigned URLs.
const DefaultPresignTTL = 15 * time.Minute

var (
	ErrPresignInvalid = errors.New("invalid presigned URL signature")
	ErrPresignExpired = errors.New("presigned URL expired")
)

// URLSigner produces presigned object URLs for upload/download flows. Local
// mode returns PDM API relative URLs signed with the local HMAC key; S3 mode
// returns direct S3-compatible SigV4 presigned URLs.
type URLSigner interface {
	PresignedURL(method, digest string, at time.Time) (string, time.Time, error)
}

// Presigner creates and verifies HMAC-signed local presigned URLs. This is the
// local-mode realization of ServeDirectURL; an S3/MinIO adapter can replace it
// later behind the same contract.
type Presigner struct {
	keyring *keyring.Keyring
	ttl     time.Duration
}

// NewPresigner builds a legacy single-key presigner with the given HMAC key
// and URL lifetime.
func NewPresigner(key []byte, ttl time.Duration) *Presigner {
	return NewPresignerFromKeyring(keyring.NewSingle(keyring.LegacyID, key), ttl)
}

// NewPresignerFromKeyring builds a presigner whose active key signs new URLs
// while retained previous keys remain accepted during rotation.
func NewPresignerFromKeyring(kr *keyring.Keyring, ttl time.Duration) *Presigner {
	if ttl <= 0 {
		ttl = DefaultPresignTTL
	}
	return &Presigner{keyring: kr, ttl: ttl}
}

// PresignedURL returns the local PDM object URL and its expiry for method and
// digest. The URL is relative to the PDM API origin, preserving existing
// /api/v1/objects/{sha256} upload/download flows.
func (p *Presigner) PresignedURL(method, digest string, at time.Time) (string, time.Time, error) {
	if !digestPattern.MatchString(digest) {
		return "", time.Time{}, ErrInvalidDigest
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	expires, signature := p.Sign(method, digest, at)
	return fmt.Sprintf("/api/v1/objects/%s?expires=%d&signature=%s", digest, expires, signature),
		time.Unix(expires, 0).UTC(), nil
}

// Sign returns the expiry unix timestamp and signature for method and digest.
func (p *Presigner) Sign(method, digest string, at time.Time) (int64, string) {
	expires := at.UTC().Add(p.ttl).Unix()
	return expires, p.Signature(method, digest, expires)
}

// Signature computes the HMAC signature bound to method, digest, and expiry
// using the active signing key.
func (p *Presigner) Signature(method, digest string, expires int64) string {
	if p == nil || p.keyring == nil {
		return ""
	}
	return signatureWithKey(p.keyring.CurrentKey(), method, digest, expires)
}

func signatureWithKey(key []byte, method, digest string, expires int64) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(method))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(digest))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(strconv.FormatInt(expires, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify validates a presigned URL signature and expiry.
func (p *Presigner) Verify(method, digest, expiresRaw, signature string, at time.Time) error {
	if !digestPattern.MatchString(digest) {
		return ErrPresignInvalid
	}
	expires, err := strconv.ParseInt(expiresRaw, 10, 64)
	if err != nil {
		return ErrPresignInvalid
	}
	if p == nil || p.keyring == nil {
		return ErrPresignInvalid
	}
	matched := false
	for _, key := range p.keyring.Keys() {
		expected := signatureWithKey(key, method, digest, expires)
		if subtle.ConstantTimeCompare([]byte(expected), []byte(signature)) == 1 {
			matched = true
			break
		}
	}
	if !matched {
		return ErrPresignInvalid
	}
	if at.UTC().Unix() > expires {
		return ErrPresignExpired
	}
	return nil
}

// PresignedPutURL returns a local PDM PUT object URL signed over digest,
// sizeBytes, and expiry.
func (p *Presigner) PresignedPutURL(digest string, sizeBytes int64, at time.Time) (string, time.Time, error) {
	if !digestPattern.MatchString(digest) {
		return "", time.Time{}, ErrInvalidDigest
	}
	if sizeBytes < 0 {
		return "", time.Time{}, fmt.Errorf("size_bytes must not be negative")
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	expires, signature := p.SignPut(digest, sizeBytes, at)
	return fmt.Sprintf("/api/v1/objects/%s?size=%d&expires=%d&signature=%s", digest, sizeBytes, expires, signature),
		time.Unix(expires, 0).UTC(), nil
}

// SignPut returns the expiry unix timestamp and signature bound to PUT,
// digest, sizeBytes, and expiry.
func (p *Presigner) SignPut(digest string, sizeBytes int64, at time.Time) (int64, string) {
	expires := at.UTC().Add(p.ttl).Unix()
	return expires, p.PutSignature(digest, sizeBytes, expires)
}

// PutSignature computes the HMAC signature bound to PUT, digest, sizeBytes,
// and expiry using the active signing key.
func (p *Presigner) PutSignature(digest string, sizeBytes int64, expires int64) string {
	if p == nil || p.keyring == nil {
		return ""
	}
	return putSignatureWithKey(p.keyring.CurrentKey(), digest, sizeBytes, expires)
}

func putSignatureWithKey(key []byte, digest string, sizeBytes int64, expires int64) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("PUT\n"))
	_, _ = mac.Write([]byte(digest))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(strconv.FormatInt(sizeBytes, 10)))
	_, _ = mac.Write([]byte("\n"))
	_, _ = mac.Write([]byte(strconv.FormatInt(expires, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyPut validates a signed local PUT URL's signature, expiry, and
// declared sizeBytes. It rejects missing, malformed, negative, or tampered
// sizes and returns the verified size.
func (p *Presigner) VerifyPut(digest, sizeRaw, expiresRaw, signature string, at time.Time) (int64, error) {
	if !digestPattern.MatchString(digest) {
		return 0, ErrPresignInvalid
	}
	sizeBytes, err := strconv.ParseInt(sizeRaw, 10, 64)
	if err != nil || sizeBytes < 0 || strconv.FormatInt(sizeBytes, 10) != sizeRaw {
		return 0, ErrPresignInvalid
	}
	expires, err := strconv.ParseInt(expiresRaw, 10, 64)
	if err != nil {
		return 0, ErrPresignInvalid
	}
	if p == nil || p.keyring == nil {
		return 0, ErrPresignInvalid
	}
	matched := false
	for _, key := range p.keyring.Keys() {
		expected := putSignatureWithKey(key, digest, sizeBytes, expires)
		if subtle.ConstantTimeCompare([]byte(expected), []byte(signature)) == 1 {
			matched = true
			break
		}
	}
	if !matched {
		return 0, ErrPresignInvalid
	}
	if at.UTC().Unix() > expires {
		return 0, ErrPresignExpired
	}
	return sizeBytes, nil
}

// LoadOrCreateKey loads a 32-byte hexadecimal signing key from path or creates
// a new random key with restrictive permissions.
func LoadOrCreateKey(path string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("presign key path must not be empty")
	}
	if key, err := readKey(path); err == nil {
		return key, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create presign key directory: %w", err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate presign key: %w", err)
	}
	encoded := hex.EncodeToString(key) + "\n"
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return readKey(path)
		}
		return nil, fmt.Errorf("create presign key: %w", err)
	}
	if _, err := file.WriteString(encoded); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("write presign key: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close presign key: %w", err)
	}
	return key, nil
}

func readKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(raw))
	key, err := hex.DecodeString(trimmed)
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("invalid presign key %q: expected 32-byte hex key", path)
	}
	return key, nil
}
