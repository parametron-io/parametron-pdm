package keyring_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/keyring"
)

func TestKeyringLoadCreateEncryptDecryptAndRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "notification.key")
	kr, err := keyring.LoadOrCreate(path)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if kr.KeyCount() != 1 || kr.CurrentID() == "" || kr.CurrentID() == keyring.LegacyID {
		t.Fatalf("unexpected fresh keyring metadata: count=%d current=%q", kr.KeyCount(), kr.CurrentID())
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file permissions = %v err=%v", info, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), string(kr.CurrentKey())) {
		t.Fatalf("key file should store hex not raw key bytes")
	}
	before, err := kr.Encrypt("secret-value")
	if err != nil || !strings.HasPrefix(before, "v2:"+kr.CurrentID()+":") || strings.Contains(before, "secret-value") {
		t.Fatalf("encrypt fresh = %q err=%v", before, err)
	}
	plain, err := kr.Decrypt(before)
	if err != nil || plain != "secret-value" {
		t.Fatalf("decrypt fresh = %q err=%v", plain, err)
	}
	// Reload from disk decrypts existing values.
	reloaded, err := keyring.LoadExisting(path)
	if err != nil {
		t.Fatalf("LoadExisting: %v", err)
	}
	if plain, err := reloaded.Decrypt(before); err != nil || plain != "secret-value" {
		t.Fatalf("reloaded decrypt = %q err=%v", plain, err)
	}
	// Rotate: old value decrypts using retained previous key, new writes use new ID.
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	result, err := keyring.RotateFile(path, now, "notification")
	if err != nil || result.PreviousKeyID != kr.CurrentID() || result.CurrentKeyID == result.PreviousKeyID ||
		result.KeyCount != 2 || result.RotatedAt != now.Format(time.RFC3339Nano) || result.Kind != "notification" {
		t.Fatalf("RotateFile = %+v err=%v", result, err)
	}
	rotatedInfo, err := os.Stat(path)
	if err != nil || rotatedInfo.Mode().Perm() != 0o600 {
		t.Fatalf("rotated key permissions = %v err=%v", rotatedInfo, err)
	}
	rotated, err := keyring.LoadExisting(path)
	if err != nil {
		t.Fatalf("load rotated: %v", err)
	}
	if plain, err := rotated.Decrypt(before); err != nil || plain != "secret-value" {
		t.Fatalf("old value after rotation = %q err=%v", plain, err)
	}
	after, err := rotated.Encrypt("new-secret")
	if err != nil || !strings.HasPrefix(after, "v2:"+result.CurrentKeyID+":") || after == before {
		t.Fatalf("encrypt after rotation = %q err=%v", after, err)
	}
	if plain, err := rotated.Decrypt(after); err != nil || plain != "new-secret" {
		t.Fatalf("decrypt new after rotation = %q err=%v", plain, err)
	}
	// Removing previous key makes old value undecryptable but keeps new value valid.
	manual := keyring.NewSingle(rotated.CurrentID(), rotated.CurrentKey())
	if _, err := manual.Decrypt(before); !errors.Is(err, keyring.ErrDecryptFailed) && !errors.Is(err, keyring.ErrUnknownKeyID) {
		t.Fatalf("old value unexpectedly decrypted without old key: %v", err)
	}
	if plain, err := manual.Decrypt(after); err != nil || plain != "new-secret" {
		t.Fatalf("manual current decrypt = %q err=%v", plain, err)
	}
	if _, err := rotated.Decrypt("v1:!!!"); !errors.Is(err, keyring.ErrDecryptFailed) {
		t.Fatalf("malformed v1 err=%v", err)
	}
	if _, err := rotated.Decrypt("v2:missing-key:AAAA"); !errors.Is(err, keyring.ErrUnknownKeyID) {
		t.Fatalf("unknown v2 key err=%v", err)
	}
	if _, err := rotated.Decrypt("v3:abc"); !errors.Is(err, keyring.ErrDecryptFailed) {
		t.Fatalf("unsupported envelope err=%v", err)
	}
}

func TestLegacyHexKeyringV1CompatibilityRotationAndCLI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "notification.key")
	legacyKey := []byte("0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(path, []byte(strings.ToUpper("")+hexEncode(legacyKey)+"\n"), 0o600); err != nil {
		t.Fatalf("write legacy key: %v", err)
	}
	kr, err := keyring.LoadExisting(path)
	if err != nil || kr.CurrentID() != keyring.LegacyID || kr.KeyCount() != 1 {
		t.Fatalf("legacy load = %+v err=%v", kr, err)
	}
	legacyEncrypted, err := kr.Encrypt("legacy-secret")
	if err != nil || !strings.HasPrefix(legacyEncrypted, "v1:") {
		t.Fatalf("legacy encrypt = %q err=%v", legacyEncrypted, err)
	}
	// Legacy file can be rotated to JSON keyring while preserving v1 decrypt.
	result, err := keyring.RotateFile(path, time.Now().UTC(), "notification")
	if err != nil || result.PreviousKeyID != keyring.LegacyID || result.KeyCount != 2 {
		t.Fatalf("legacy rotate = %+v err=%v", result, err)
	}
	rotated, err := keyring.LoadExisting(path)
	if err != nil {
		t.Fatalf("load rotated legacy: %v", err)
	}
	if plain, err := rotated.Decrypt(legacyEncrypted); err != nil || plain != "legacy-secret" {
		t.Fatalf("v1 decrypt after legacy rotation = %q err=%v", plain, err)
	}
	v2, err := rotated.Encrypt("rotated-secret")
	if err != nil || !strings.HasPrefix(v2, "v2:") {
		t.Fatalf("new v2 = %q err=%v", v2, err)
	}
	// CLI rotate one target and emits metadata without key material.
	var stdout, stderr strings.Builder
	if err := keyring.RunCLI(context.Background(), []string{"rotate", "--notification-key-file", path}, &stdout, &stderr); err != nil {
		t.Fatalf("RunCLI rotate: %v stderr=%s", err, stderr.String())
	}
	var cliResult keyring.RotationResult
	if err := json.Unmarshal([]byte(stdout.String()), &cliResult); err != nil || cliResult.Kind != "notification" ||
		cliResult.Path != path || cliResult.KeyCount != 3 || cliResult.CurrentKeyID == "" {
		t.Fatalf("CLI rotation result = %s err=%v", stdout.String(), err)
	}
	if strings.Contains(stdout.String(), hexEncode(legacyKey)) || strings.Contains(stdout.String(), "rotated-secret") {
		t.Fatalf("CLI rotation leaked key material: %s", stdout.String())
	}
	for _, args := range [][]string{
		nil,
		{"unknown"},
		{"rotate"},
		{"rotate", "--kind", "other", "--key-file", path},
		{"rotate", "--notification-key-file", path, "--key-file", path},
		{"rotate", "--notification-key-file", filepath.Join(dir, "missing")},
	} {
		stdout.Reset()
		if err := keyring.RunCLI(context.Background(), args, &stdout, &stderr); err == nil {
			t.Fatalf("expected CLI error for args %v", args)
		}
	}
}

func TestKeyringRejectsInvalidFilesAndEmptyValues(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"empty":           " \n",
		"bad-hex":         "not-hex\n",
		"short-hex":       "abcd\n",
		"wrong-version":   `{"version":2,"current":"kid-a","keys":[{"id":"kid-a","key":"0000000000000000000000000000000000000000000000000000000000000000"}]}`,
		"missing-current": `{"version":1,"current":"kid-x","keys":[{"id":"kid-a","key":"0000000000000000000000000000000000000000000000000000000000000000"}]}`,
		"duplicate-id":    `{"version":1,"current":"kid-a","keys":[{"id":"kid-a","key":"0000000000000000000000000000000000000000000000000000000000000000"},{"id":"kid-a","key":"1111111111111111111111111111111111111111111111111111111111111111"}]}`,
		"unknown-field":   `{"version":1,"current":"kid-a","keys":[{"id":"kid-a","key":"0000000000000000000000000000000000000000000000000000000000000000"}],"extra":true}`,
	}
	for name, content := range cases {
		path := filepath.Join(dir, name+".key")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if _, err := keyring.LoadExisting(path); err == nil {
			t.Fatalf("expected invalid keyring error for %s", name)
		}
	}
	if _, err := keyring.LoadExisting(filepath.Join(dir, "missing.key")); !errors.Is(err, keyring.ErrKeyFileNotFound) {
		t.Fatalf("missing key file err=%v", err)
	}
	var kr *keyring.Keyring
	if encrypted, err := kr.Encrypt(""); err != nil || encrypted != "" {
		t.Fatalf("nil empty encrypt = %q err=%v", encrypted, err)
	}
	if plain, err := kr.Decrypt(""); err != nil || plain != "" {
		t.Fatalf("nil empty decrypt = %q err=%v", plain, err)
	}
}

func hexEncode(data []byte) string {
	const alphabet = "0123456789abcdef"
	out := make([]byte, 0, len(data)*2)
	for _, b := range data {
		out = append(out, alphabet[b>>4], alphabet[b&0x0f])
	}
	return string(out)
}
