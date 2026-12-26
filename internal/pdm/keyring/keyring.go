// Package keyring manages local versioned 256-bit keys for notification
// encryption and presigned URL signing, including local rotation.
package keyring

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	FileVersion = 1
	LegacyID    = "legacy"
	KeyBytes    = 32
	maxKeyCount = 128
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

var (
	ErrInvalidKeyring  = errors.New("invalid keyring file")
	ErrKeyFileNotFound = errors.New("key file not found")
	ErrUnknownKeyID    = errors.New("unknown key id")
	ErrDecryptFailed   = errors.New("encrypted value could not be decrypted")
)

// Entry is one key version. IDs are non-secret stable identifiers.
type Entry struct {
	ID        string `json:"id"`
	Key       string `json:"key,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	RetiredAt string `json:"retired_at,omitempty"`
}

// fileFormat is the persisted JSON keyring.
type fileFormat struct {
	Version int     `json:"version"`
	Current string  `json:"current"`
	Keys    []Entry `json:"keys"`
}

// Keyring holds the active key and retained previous keys.
type Keyring struct {
	current string
	order   []string
	keys    map[string][]byte
	entries map[string]Entry
}

func newEmpty(current string) *Keyring {
	return &Keyring{current: current, keys: map[string][]byte{}, entries: map[string]Entry{}}
}

func KeyID(key []byte) string {
	sum := sha256.Sum256(key)
	return "kid-" + hex.EncodeToString(sum[:8])
}

func validateEntry(entry Entry) ([]byte, error) {
	if !idPattern.MatchString(entry.ID) {
		return nil, fmt.Errorf("%w: invalid key id", ErrInvalidKeyring)
	}
	decoded, err := hex.DecodeString(strings.TrimSpace(entry.Key))
	if err != nil || len(decoded) != KeyBytes {
		return nil, fmt.Errorf("%w: key %q must be 32-byte hex", ErrInvalidKeyring, entry.ID)
	}
	return decoded, nil
}

// NewSingle constructs a single-key keyring (used for legacy constructors and
// tests). IDs are preserved in encryption metadata.
func NewSingle(id string, key []byte) *Keyring {
	if strings.TrimSpace(id) == "" {
		id = LegacyID
	}
	if key == nil {
		return nil
	}
	copied := append([]byte(nil), key...)
	kr := newEmpty(id)
	kr.keys[id] = copied
	kr.order = []string{id}
	kr.entries[id] = Entry{ID: id}
	return kr
}

// FromLegacyID returns a copy of the keyring with the given current ID and keys
// derived by fn (used to preserve legacy sha256(raw-key) notification keys).
func (k *Keyring) Derive(fn func([]byte) []byte) *Keyring {
	if k == nil || fn == nil {
		return nil
	}
	derived := newEmpty(k.current)
	for _, id := range k.order {
		key := fn(append([]byte(nil), k.keys[id]...))
		derived.keys[id] = append([]byte(nil), key...)
		derived.order = append(derived.order, id)
		entry := k.entries[id]
		derived.entries[id] = entry
	}
	return derived
}

func (k *Keyring) CurrentID() string {
	if k == nil {
		return ""
	}
	return k.current
}

func (k *Keyring) CurrentKey() []byte {
	if k == nil {
		return nil
	}
	return append([]byte(nil), k.keys[k.current]...)
}

func (k *Keyring) KeyCount() int {
	if k == nil {
		return 0
	}
	return len(k.order)
}

func (k *Keyring) Keys() [][]byte {
	if k == nil {
		return nil
	}
	result := make([][]byte, 0, len(k.order))
	if key := k.keys[k.current]; len(key) > 0 {
		result = append(result, append([]byte(nil), key...))
	}
	for _, id := range k.order {
		if id == k.current {
			continue
		}
		if key := k.keys[id]; len(key) > 0 {
			result = append(result, append([]byte(nil), key...))
		}
	}
	return result
}

func (k *Keyring) Entries() []Entry {
	if k == nil {
		return nil
	}
	result := make([]Entry, 0, len(k.order))
	for _, id := range k.order {
		entry := k.entries[id]
		entry.Key = "" // never expose key material through metadata accessors
		result = append(result, entry)
	}
	return result
}

func parseFile(data []byte) (*Keyring, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var file fileFormat
	if err := decoder.Decode(&file); err != nil {
		return nil, ErrInvalidKeyring
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, ErrInvalidKeyring
	}
	if file.Version != FileVersion || !idPattern.MatchString(file.Current) || len(file.Keys) == 0 || len(file.Keys) > maxKeyCount {
		return nil, ErrInvalidKeyring
	}
	kr := newEmpty(file.Current)
	for _, entry := range file.Keys {
		if _, exists := kr.keys[entry.ID]; exists {
			return nil, fmt.Errorf("%w: duplicate key id", ErrInvalidKeyring)
		}
		decoded, err := validateEntry(entry)
		if err != nil {
			return nil, err
		}
		kr.keys[entry.ID] = decoded
		kr.order = append(kr.order, entry.ID)
		stored := entry
		stored.Key = ""
		kr.entries[entry.ID] = stored
	}
	if _, exists := kr.keys[file.Current]; !exists {
		return nil, fmt.Errorf("%w: current key id is missing", ErrInvalidKeyring)
	}
	return kr, nil
}

func parseLegacyHex(data []byte) (*Keyring, error) {
	trimmed := strings.TrimSpace(string(data))
	key, err := hex.DecodeString(trimmed)
	if err != nil || len(key) != KeyBytes {
		return nil, ErrInvalidKeyring
	}
	kr := newEmpty(LegacyID)
	kr.keys[LegacyID] = key
	kr.order = []string{LegacyID}
	kr.entries[LegacyID] = Entry{ID: LegacyID}
	return kr, nil
}

// LoadExisting loads a JSON keyring or legacy 32-byte hex key file.
func LoadExisting(path string) (*Keyring, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("key file path must not be empty")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrKeyFileNotFound
		}
		return nil, fmt.Errorf("read key file: %w", err)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, ErrInvalidKeyring
	}
	if trimmed[0] == '{' {
		return parseFile(data)
	}
	return parseLegacyHex(data)
}

// LoadOrCreate loads an existing keyring/legacy key file or creates a new
// JSON keyring with mode 0600.
func LoadOrCreate(path string) (*Keyring, error) {
	kr, err := LoadExisting(path)
	if err == nil {
		return kr, nil
	}
	if !errors.Is(err, ErrKeyFileNotFound) {
		return nil, err
	}
	key := make([]byte, KeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate key: %w", err)
	}
	id := KeyID(key)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	created := newEmpty(id)
	created.keys[id] = key
	created.order = []string{id}
	created.entries[id] = Entry{ID: id, CreatedAt: now}
	if err := WriteFile(path, created); err != nil {
		return nil, err
	}
	return created, nil
}

// WriteFile atomically writes the keyring JSON with 0600 permissions.
func WriteFile(path string, kr *Keyring) error {
	if kr == nil || strings.TrimSpace(path) == "" {
		return errors.New("keyring and path are required")
	}
	file := fileFormat{Version: FileVersion, Current: kr.current, Keys: make([]Entry, 0, len(kr.order))}
	for _, id := range kr.order {
		entry := kr.entries[id]
		entry.ID = id
		entry.Key = hex.EncodeToString(kr.keys[id])
		file.Keys = append(file.Keys, entry)
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("encode keyring: %w", err)
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create key directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".keyring-*")
	if err != nil {
		return fmt.Errorf("create temporary keyring: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return fmt.Errorf("protect temporary keyring: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write temporary keyring: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temporary keyring: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temporary keyring: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("commit keyring: %w", err)
	}
	return nil
}

// RotationResult describes one key rotation without exposing key material.
type RotationResult struct {
	Kind          string `json:"kind,omitempty"`
	Path          string `json:"path"`
	PreviousKeyID string `json:"previous_key_id"`
	CurrentKeyID  string `json:"current_key_id"`
	KeyCount      int    `json:"key_count"`
	RotatedAt     string `json:"rotated_at"`
}

// Rotate creates a new active key while retaining previous keys so existing
// encrypted values and presigned URLs remain decryptable/verifiable.
func Rotate(kr *Keyring, now time.Time) (*Keyring, string, string, error) {
	if kr == nil || len(kr.keys) == 0 {
		return nil, "", "", ErrInvalidKeyring
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if len(kr.order) >= maxKeyCount {
		return nil, "", "", fmt.Errorf("%w: keyring key limit reached", ErrInvalidKeyring)
	}
	var newKey []byte
	var newID string
	for attempt := 0; attempt < 8; attempt++ {
		candidate := make([]byte, KeyBytes)
		if _, err := rand.Read(candidate); err != nil {
			return nil, "", "", fmt.Errorf("generate rotation key: %w", err)
		}
		candidateID := KeyID(candidate)
		if _, exists := kr.keys[candidateID]; !exists {
			newKey = candidate
			newID = candidateID
			break
		}
	}
	if newKey == nil {
		return nil, "", "", errors.New("generate unique rotation key failed")
	}
	previous := kr.current
	nowText := now.UTC().Format(time.RFC3339Nano)
	next := newEmpty(newID)
	for _, id := range kr.order {
		entry := kr.entries[id]
		if id == previous && entry.RetiredAt == "" {
			entry.RetiredAt = nowText
		}
		next.keys[id] = append([]byte(nil), kr.keys[id]...)
		next.order = append(next.order, id)
		next.entries[id] = entry
	}
	next.keys[newID] = newKey
	next.order = append(next.order, newID)
	next.entries[newID] = Entry{ID: newID, CreatedAt: nowText}
	return next, previous, newID, nil
}

// RotateFile loads an existing key file, rotates it, and atomically writes it.
func RotateFile(path string, now time.Time, kind string) (RotationResult, error) {
	kr, err := LoadExisting(path)
	if err != nil {
		return RotationResult{}, err
	}
	next, previous, current, err := Rotate(kr, now)
	if err != nil {
		return RotationResult{}, err
	}
	if err := WriteFile(path, next); err != nil {
		return RotationResult{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return RotationResult{
		Kind: kind, Path: path, PreviousKeyID: previous, CurrentKeyID: current,
		KeyCount: next.KeyCount(), RotatedAt: now.UTC().Format(time.RFC3339Nano),
	}, nil
}

func validateAESKey(key []byte) error {
	if len(key) != 32 {
		return errors.New("key must be 32 bytes for AES-256")
	}
	return nil
}

func sealWithKey(key []byte, plaintext string) ([]byte, error) {
	if err := validateAESKey(key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, []byte(plaintext), nil), nil
}

func openWithKey(key []byte, payload []byte) (string, error) {
	if err := validateAESKey(key); err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(payload) < gcm.NonceSize() {
		return "", ErrDecryptFailed
	}
	plaintext, err := gcm.Open(nil, payload[:gcm.NonceSize()], payload[gcm.NonceSize():], nil)
	if err != nil {
		return "", ErrDecryptFailed
	}
	return string(plaintext), nil
}

// Encrypt encrypts plaintext with the active key. Legacy-only keyrings keep the
// existing v1 envelope; rotated/versioned keyrings use v2:<keyID>:<payload>.
func (k *Keyring) Encrypt(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if k == nil || len(k.keys[k.current]) == 0 {
		return "", ErrInvalidKeyring
	}
	sealed, err := sealWithKey(k.keys[k.current], plaintext)
	if err != nil {
		return "", err
	}
	encoded := base64.StdEncoding.EncodeToString(sealed)
	if k.current == LegacyID {
		return "v1:" + encoded, nil
	}
	return "v2:" + k.current + ":" + encoded, nil
}

// Decrypt decrypts v1 legacy values by trying all retained keys, and v2 values
// by the key id embedded in the envelope.
func (k *Keyring) Decrypt(encoded string) (string, error) {
	if encoded == "" {
		return "", nil
	}
	if k == nil {
		return "", ErrInvalidKeyring
	}
	switch {
	case strings.HasPrefix(encoded, "v1:"):
		payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(encoded, "v1:"))
		if err != nil {
			return "", ErrDecryptFailed
		}
		// Try active key first, then retained previous keys.
		for _, key := range k.Keys() {
			if plaintext, openErr := openWithKey(key, payload); openErr == nil {
				return plaintext, nil
			}
		}
		return "", ErrDecryptFailed
	case strings.HasPrefix(encoded, "v2:"):
		rest := strings.TrimPrefix(encoded, "v2:")
		separator := strings.Index(rest, ":")
		if separator <= 0 {
			return "", ErrDecryptFailed
		}
		keyID := rest[:separator]
		payloadText := rest[separator+1:]
		key, ok := k.keys[keyID]
		if !ok {
			return "", ErrUnknownKeyID
		}
		payload, err := base64.StdEncoding.DecodeString(payloadText)
		if err != nil {
			return "", ErrDecryptFailed
		}
		return openWithKey(key, payload)
	default:
		return "", ErrDecryptFailed
	}
}

// Inspect returns metadata for a key file without key material.
func Inspect(path string) (map[string]any, error) {
	kr, err := LoadExisting(path)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"path": path, "current_key_id": kr.CurrentID(), "key_count": kr.KeyCount(),
		"keys": kr.Entries(),
	}, nil
}
