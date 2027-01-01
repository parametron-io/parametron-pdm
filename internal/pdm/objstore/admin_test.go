package objstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestClassifyAdminErrorCodesAndNoSecretText(t *testing.T) {
	secret := "s3-secret-value-never-leak"
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"timeout", context.DeadlineExceeded, "storage_timeout"},
		{"not found", ErrObjectNotFound, "storage_object_missing"},
		{"corrupt", ErrObjectCorrupt, "storage_verification_failed"},
		{"full local", &os.PathError{Op: "write", Path: "objects", Err: syscall.ENOSPC}, "storage_full"},
		{"readonly local", &os.PathError{Op: "write", Path: "objects", Err: syscall.EROFS}, "storage_read_only"},
		{"s3 wrong key", errors.Join(ErrBackendFailure, &s3StatusError{Status: 403, Code: "SignatureDoesNotMatch", Message: secret}), "storage_auth_failed"},
		{"s3 access denied", errors.Join(ErrBackendFailure, &s3StatusError{Status: 403, Code: "AccessDenied", Message: secret}), "storage_access_denied"},
		{"s3 full", errors.Join(ErrBackendUnavailable, &s3StatusError{Status: 507, Code: "XMinioStorageFull", Message: secret}), "storage_full"},
		{"s3 no bucket", errors.Join(ErrBackendFailure, &s3StatusError{Status: 404, Code: "NoSuchBucket", Message: secret}), "storage_bucket_not_found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, message := ClassifyAdminError(tc.err)
			if code != tc.code || message == "" || strings.Contains(message, secret) {
				t.Fatalf("ClassifyAdminError = %q %q, want %q and no secret", code, message, tc.code)
			}
		})
	}
}

func TestLocalReservedAdminTestObjectOutsideHashNamespace(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	local := NewLocal(root)
	if err := local.PutAdminStorageTestObject(ctx, []byte(ServerStorageTestContent)); err != nil {
		t.Fatalf("PutAdminStorageTestObject: %v", err)
	}
	path := filepath.Join(root, ServerStorageTestObjectName)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("reserved admin test object missing: %v", err)
	}
	// Same content as a normal user file is stored under its hash and listed.
	sum := sha256.Sum256([]byte(ServerStorageTestContent))
	digest := hex.EncodeToString(sum[:])
	if _, err := local.Put(ctx, digest, strings.NewReader(ServerStorageTestContent)); err != nil {
		t.Fatalf("Put user object with same content: %v", err)
	}
	listed, err := local.List(ctx)
	if err != nil || len(listed) != 1 || listed[0].SHA256 != digest {
		t.Fatalf("List = %+v err=%v, want only user hash object", listed, err)
	}
	if err := local.DeleteAdminStorageTestObject(ctx); err != nil {
		t.Fatalf("DeleteAdminStorageTestObject: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("reserved admin test object still exists: %v", err)
	}
	if _, err := local.Read(ctx, digest); err != nil {
		t.Fatalf("user object with same content was affected: %v", err)
	}
}
