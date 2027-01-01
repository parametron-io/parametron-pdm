package objstore

import (
	"context"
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

func TestLocalListHidesReservedServerStorageTestObject(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	local := NewLocal(root)
	if _, err := local.Put(ctx, ServerStorageTestSHA256, strings.NewReader(ServerStorageTestContent)); err != nil {
		t.Fatalf("Put reserved: %v", err)
	}
	listed, err := local.List(ctx)
	if err != nil || len(listed) != 0 {
		t.Fatalf("List = %+v err=%v, want reserved digest hidden", listed, err)
	}
	path := filepath.Join(root, ServerStorageTestSHA256[:2], ServerStorageTestSHA256)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("reserved object content missing: %v", err)
	}
	if err := local.Delete(ctx, ServerStorageTestSHA256); err != nil {
		t.Fatalf("Delete reserved: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("reserved object still exists: %v", err)
	}
}
