// Package auth provides password hashing and opaque bearer-token generation
// for PDM production identity.
package auth

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
)

const (
	PasswordAlgorithm  = "pbkdf2-sha256"
	PasswordIterations = 210000
	passwordSaltBytes  = 16
	passwordKeyBytes   = 32
	maxIterations      = 1000000
	minIterations      = 10000
	TokenRandomBytes   = 32
)

var (
	ErrInvalidHash     = errors.New("invalid password hash")
	ErrUnsupportedAlgo = errors.New("unsupported password algorithm")
	dummyHashOnce      sync.Once
	dummyPasswordHash  string
)

// HashPassword derives a salted PBKDF2-HMAC-SHA256 password hash encoded as
// pbkdf2-sha256$iterations$salt$hash.
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("password must not be empty")
	}
	salt := make([]byte, passwordSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	derived, err := pbkdf2.Key(sha256.New, password, salt, PasswordIterations, passwordKeyBytes)
	if err != nil {
		return "", fmt.Errorf("derive password hash: %w", err)
	}
	return fmt.Sprintf("%s$%d$%s$%s", PasswordAlgorithm, PasswordIterations,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(derived)), nil
}

// VerifyPassword verifies a password against an encoded PBKDF2 hash using
// constant-time comparison.
func VerifyPassword(encoded, password string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 {
		return false, ErrInvalidHash
	}
	if parts[0] != PasswordAlgorithm {
		return false, ErrUnsupportedAlgo
	}
	var iterations int
	if _, err := fmt.Sscanf(parts[1], "%d", &iterations); err != nil || iterations < minIterations || iterations > maxIterations {
		return false, ErrInvalidHash
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false, ErrInvalidHash
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(expected) == 0 {
		return false, ErrInvalidHash
	}
	derived, err := pbkdf2.Key(sha256.New, password, salt, iterations, len(expected))
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(derived, expected) == 1, nil
}

// DummyVerify performs password derivation against a generated dummy hash so
// unknown-user login attempts do not short-circuit verification work.
func DummyVerify(password string) {
	dummyHashOnce.Do(func() {
		if hash, err := HashPassword("parametron-dummy-password-not-used"); err == nil {
			dummyPasswordHash = hash
		}
	})
	if dummyPasswordHash != "" {
		_, _ = VerifyPassword(dummyPasswordHash, password)
	}
}

// GenerateToken creates a prefixed opaque bearer token and its SHA-256 hex
// hash suitable for at-rest storage. The raw token is returned only to the
// caller that issued it.
func GenerateToken(prefix string) (token string, tokenHash string, err error) {
	if !strings.HasPrefix(prefix, "pdp_") {
		return "", "", errors.New("token prefix must start with pdp_")
	}
	random := make([]byte, TokenRandomBytes)
	if _, err := rand.Read(random); err != nil {
		return "", "", fmt.Errorf("generate token: %w", err)
	}
	token = prefix + base64.RawURLEncoding.EncodeToString(random)
	return token, HashToken(token), nil
}

// HashToken returns the stable SHA-256 hex digest used to look up bearer tokens.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// TokenPrefix returns the non-secret display prefix stored with API tokens.
func TokenPrefix(token string) string {
	const prefixLength = 16
	if len(token) <= prefixLength {
		return token
	}
	return token[:prefixLength]
}
