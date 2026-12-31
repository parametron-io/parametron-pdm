package service

import (
	"context"
	"errors"
	"io"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/store"
)

// UploadTarget describes a presigned object upload target.
type UploadTarget struct {
	SHA256         string `json:"sha256"`
	SizeBytes      int64  `json:"size_bytes"`
	UploadURL      string `json:"upload_url"`
	ExpiresAt      string `json:"expires_at"`
	AlreadyPresent bool   `json:"already_present"`
}

// CreateUploadTarget validates repository existence, permission and object
// digest/size and returns a presigned PUT URL for uploading content.
func (s *Service) CreateUploadTarget(ctx context.Context, actor model.User, repoID int64, digest string, sizeBytes int64) (UploadTarget, error) {
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return UploadTarget{}, err
	}
	decision, err := s.repoAccessDecisionForRepo(ctx, actor, repo)
	if err != nil {
		return UploadTarget{}, err
	}
	if repo.IsConfigRepo && !decision.allows(PermissionPolicyAdmin) {
		return UploadTarget{}, model.ErrForbidden
	}
	if !decision.allows(PermissionRepoCheckin) && !decision.allows(PermissionRepoWrite) {
		return UploadTarget{}, model.ErrForbidden
	}
	if err := model.ValidateSHA256(digest); err != nil {
		return UploadTarget{}, err
	}
	if sizeBytes < 0 {
		return UploadTarget{}, model.NewError("invalid_request", "size_bytes must not be negative")
	}

	now := time.Now().UTC()
	alreadyPresent := false
	info, err := s.objects.Stat(ctx, digest)
	switch {
	case err == nil:
		if info.SizeBytes != sizeBytes {
			return UploadTarget{}, model.NewErrorWithDetails("object_conflict", "existing object size does not match requested size", map[string]any{
				"sha256":            digest,
				"existingSizeBytes": info.SizeBytes,
			})
		}
		alreadyPresent = true
	case errors.Is(err, objstore.ErrObjectNotFound):
	default:
		return UploadTarget{}, model.NewError("storage_failed", "object storage stat failed")
	}

	if err := s.store.ReserveProjectQuota(ctx, store.ReserveProjectQuotaParams{
		ProjectID: repo.ProjectID, RepoID: repo.ID,
		Objects:   []store.QuotaObject{{SHA256: digest, SizeBytes: sizeBytes}},
		OwnerKind: "upload", OwnerKey: "upload:" + digest,
		ActorID: actor.ID, Origin: audit.OriginAPI, Operation: "upload_target", Now: now,
	}); err != nil {
		return UploadTarget{}, wrapQuotaStorageError(err)
	}
	uploadURL, expiresAt, err := s.signedObjectURL("PUT", digest, now)
	if err != nil {
		return UploadTarget{}, model.NewError("storage_failed", "object upload URL signing failed")
	}
	return UploadTarget{
		SHA256:         digest,
		SizeBytes:      sizeBytes,
		UploadURL:      uploadURL,
		ExpiresAt:      expiresAt.UTC().Format(time.RFC3339),
		AlreadyPresent: alreadyPresent,
	}, nil
}

// VerifyObjectPresign validates a presigned object URL signature and expiry
// without reading the request body.
func (s *Service) VerifyObjectPresign(method, digest, expiresRaw, signature string) error {
	return s.verifyPresign(method, digest, expiresRaw, signature)
}

// PutObject verifies a presigned PUT URL and streams content into object
// storage, rejecting digest mismatches without creating an object.
func (s *Service) PutObject(ctx context.Context, digest, expiresRaw, signature string, body io.Reader) (objstore.Info, error) {
	if err := s.verifyPresign("PUT", digest, expiresRaw, signature); err != nil {
		return objstore.Info{}, err
	}
	info, err := s.objects.Put(ctx, digest, body)
	if err != nil {
		switch {
		case errors.Is(err, objstore.ErrDigestMismatch):
			return objstore.Info{}, model.NewError("digest_mismatch", "uploaded content does not match sha256")
		case errors.Is(err, objstore.ErrInvalidDigest):
			return objstore.Info{}, model.NewError("invalid_sha256", "sha256 must be 64 lowercase hexadecimal characters")
		default:
			return objstore.Info{}, model.NewError("storage_failed", "object upload failed")
		}
	}
	return info, nil
}

// OpenObject verifies a presigned GET URL and returns the object reader and
// metadata for streaming.
func (s *Service) OpenObject(ctx context.Context, digest, expiresRaw, signature string) (io.ReadCloser, objstore.Info, error) {
	if err := s.verifyPresign("GET", digest, expiresRaw, signature); err != nil {
		return nil, objstore.Info{}, err
	}
	info, err := s.objects.Stat(ctx, digest)
	if err != nil {
		if errors.Is(err, objstore.ErrObjectNotFound) {
			return nil, objstore.Info{}, model.NewError("object_not_found", "object not found")
		}
		return nil, objstore.Info{}, model.NewError("storage_failed", "object storage read failed")
	}
	reader, err := s.objects.Open(ctx, digest)
	if err != nil {
		if errors.Is(err, objstore.ErrObjectNotFound) {
			return nil, objstore.Info{}, model.NewError("object_not_found", "object not found")
		}
		return nil, objstore.Info{}, model.NewError("storage_failed", "object storage read failed")
	}
	return reader, info, nil
}

func (s *Service) verifyPresign(method, digest, expiresRaw, signature string) error {
	if err := s.presigner.Verify(method, digest, expiresRaw, signature, time.Now().UTC()); err != nil {
		return model.NewError("invalid_presigned_url", "presigned URL is invalid or expired")
	}
	return nil
}

func (s *Service) presignedGetURL(digest string, now time.Time) string {
	url, _, err := s.signedObjectURL("GET", digest, now)
	if err != nil {
		return ""
	}
	return url
}

func (s *Service) signedObjectURL(method, digest string, now time.Time) (string, time.Time, error) {
	signer := s.urlSigner
	if signer == nil {
		signer = s.presigner
	}
	if signer == nil {
		return "", time.Time{}, model.NewError("storage_failed", "object URL signer is not configured")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	url, expiresAt, err := signer.PresignedURL(method, digest, now)
	if err != nil {
		return "", time.Time{}, model.NewError("storage_failed", "object URL signing failed")
	}
	return url, expiresAt, nil
}
