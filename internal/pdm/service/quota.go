package service

import (
	"context"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

// GetProjectStorageQuota returns authoritative project storage usage and quota.
func (s *Service) GetProjectStorageQuota(ctx context.Context, actor model.User, projectSlug string) (model.ProjectStorageUsage, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return model.ProjectStorageUsage{}, err
	}
	if !access.Visible || !access.allows(PermissionRepoRead) {
		return model.ProjectStorageUsage{}, model.ErrForbidden
	}
	usage, err := s.store.GetProjectStorageUsage(ctx, project.ID, time.Now().UTC())
	if err != nil {
		return model.ProjectStorageUsage{}, wrapQuotaStorageError(err)
	}
	return usage, nil
}

// UpdateProjectStorageQuota updates storage_quota_bytes (nil = unlimited) and
// returns resulting authoritative usage. Requires project owner/admin
// (repo:admin ceiling).
func (s *Service) UpdateProjectStorageQuota(
	ctx context.Context,
	actor model.User,
	projectSlug string,
	quota *int64,
	meta RequestMeta,
) (model.ProjectStorageUsage, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return model.ProjectStorageUsage{}, err
	}
	if access.Archived {
		return model.ProjectStorageUsage{}, model.ErrProjectArchived
	}
	if !access.Visible || !access.allows(PermissionRepoAdmin) {
		return model.ProjectStorageUsage{}, model.ErrForbidden
	}
	if quota != nil && *quota < 0 {
		return model.ProjectStorageUsage{}, model.NewError("invalid_request", "storage_quota_bytes must be null or non-negative")
	}
	now := time.Now().UTC()
	if _, err := s.store.UpdateProjectStorageQuota(ctx, store.UpdateProjectStorageQuotaParams{
		ProjectID: project.ID, StorageQuotaBytes: quota, ActorID: actor.ID,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	}); err != nil {
		return model.ProjectStorageUsage{}, wrapQuotaStorageError(err)
	}
	usage, err := s.store.GetProjectStorageUsage(ctx, project.ID, now)
	if err != nil {
		return model.ProjectStorageUsage{}, wrapQuotaStorageError(err)
	}
	return usage, nil
}

// ReserveProjectStorageQuota is the shared quota reservation hook for
// storage-creating flows such as hard fork and restore.
func (s *Service) ReserveProjectStorageQuota(
	ctx context.Context,
	projectID, repoID int64,
	objects []store.QuotaObject,
	ownerKind, ownerKey string,
	actor model.User,
	meta RequestMeta,
) error {
	if err := s.store.ReserveProjectQuota(ctx, store.ReserveProjectQuotaParams{
		ProjectID: projectID, RepoID: repoID, Objects: objects,
		OwnerKind: ownerKind, OwnerKey: ownerKey,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress,
		Operation: ownerKind, Now: time.Now().UTC(),
	}); err != nil {
		return wrapQuotaStorageError(err)
	}
	return nil
}

// CheckProjectStorageQuota is the shared non-reserving quota check hook for
// fork/restore-style flows that create durable references directly.
func (s *Service) CheckProjectStorageQuota(
	ctx context.Context,
	projectID, repoID int64,
	objects []store.QuotaObject,
	operation string,
	actor model.User,
	meta RequestMeta,
) error {
	if err := s.store.CheckProjectStorageQuota(ctx, store.CheckProjectQuotaParams{
		ProjectID: projectID, RepoID: repoID, Objects: objects,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress,
		Operation: operation, Now: time.Now().UTC(),
	}); err != nil {
		return wrapQuotaStorageError(err)
	}
	return nil
}

func wrapQuotaStorageError(err error) error {
	if err == nil {
		return nil
	}
	if model.Code(err) != "" {
		return err
	}
	return model.NewError("storage_failed", "storage quota operation failed")
}
