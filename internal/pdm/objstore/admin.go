package objstore

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"syscall"
)

// StorageDescription is the safe, non-secret description of a configured
// object storage backend for the admin server status surface.
type StorageDescription struct {
	Type         string
	Address      string
	Bucket       string
	AccessKeySet bool
}

// Describer is implemented by object stores that can describe their backend
// without revealing secrets.
type Describer interface {
	Describe() StorageDescription
}

// AdminStorageTester is implemented by object stores that can store the
// reserved admin self-test object outside the content-addressed user file
// namespace.
type AdminStorageTester interface {
	PutAdminStorageTestObject(ctx context.Context, data []byte) error
	ReadAdminStorageTestObject(ctx context.Context) ([]byte, error)
	DeleteAdminStorageTestObject(ctx context.Context) error
}

// ServerStorageTestObjectName is the reserved non-hash object name used for
// the admin storage self-test. It is stored next to the hash prefix folders and
// can never be a stored user object name.
const ServerStorageTestObjectName = ".parametron-server-storage-test"

// ServerStorageTestContent is the small fixed payload written by the storage
// self-test.
const ServerStorageTestContent = "parametron-pdm-storage-self-test-v1\n"

// ClassifyAdminError returns a deterministic secret-free code and short message
// for object storage failures shown in admin status responses and audit data.
func ClassifyAdminError(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "storage_timeout", "object storage request timed out"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "storage_timeout", "object storage request timed out"
	}
	switch {
	case errors.Is(err, ErrObjectNotFound):
		return "storage_object_missing", "object is missing from storage"
	case errors.Is(err, ErrObjectCorrupt), errors.Is(err, ErrDigestMismatch):
		return "storage_verification_failed", "object storage verification failed"
	case errors.Is(err, ErrInvalidDigest):
		return "storage_invalid_object", "object storage request is invalid"
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "storage_full", "object storage is full"
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EROFS):
		return "storage_read_only", "object storage is read-only or not writable"
	}
	var statusErr *s3StatusError
	if errors.As(err, &statusErr) {
		code := strings.TrimSpace(statusErr.Code)
		switch {
		case statusErr.Status == http.StatusInsufficientStorage ||
			strings.Contains(strings.ToLower(code), "storagefull") ||
			strings.Contains(strings.ToLower(code), "insufficientstorage") ||
			strings.Contains(strings.ToLower(code), "quotaexceeded"):
			return "storage_full", "object storage is full"
		case code == "NoSuchBucket" || statusErr.Status == http.StatusNotFound:
			return "storage_bucket_not_found", "object storage bucket was not found"
		case code == "SignatureDoesNotMatch" || code == "InvalidAccessKeyId":
			return "storage_auth_failed", "object storage rejected its credentials"
		case statusErr.Status == http.StatusUnauthorized || statusErr.Status == http.StatusForbidden:
			return "storage_access_denied", "object storage denied access"
		case statusErr.Status == http.StatusTooManyRequests || statusErr.Status >= 500:
			return "storage_unavailable", "object storage is unavailable"
		default:
			return "storage_failed", "object storage request failed"
		}
	}
	if errors.Is(err, ErrBackendUnavailable) {
		return "storage_unavailable", "object storage is unavailable"
	}
	return "storage_failed", "object storage request failed"
}
