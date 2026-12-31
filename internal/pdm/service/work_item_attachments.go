package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/store"
)

// AddWorkItemAttachmentInput is the API input for creating attachment metadata
// or an attachment upload target.
type AddWorkItemAttachmentInput struct {
	Path        string `json:"path"`
	ContentType string `json:"content_type"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
}

// WorkItemAttachmentListFilter narrows attachment listing.
type WorkItemAttachmentListFilter struct {
	Path        string
	ContentType string
	SHA256      string
}

// WorkItemAttachmentListResult is the deterministic attachment list response.
type WorkItemAttachmentListResult struct {
	WorkItemID  int64                      `json:"work_item_id"`
	Number      int                        `json:"number"`
	Attachments []model.WorkItemAttachment `json:"attachments"`
}

type normalizedAttachmentInput struct {
	Path        string
	ContentType string
	SHA256      string
	SizeBytes   int64
}

func normalizeAttachmentInput(input AddWorkItemAttachmentInput) (normalizedAttachmentInput, error) {
	if err := model.ValidateAttachmentPath(input.Path); err != nil {
		return normalizedAttachmentInput{}, err
	}
	contentType, err := model.NormalizeAttachmentContentType(input.ContentType)
	if err != nil {
		return normalizedAttachmentInput{}, err
	}
	if err := model.ValidateSHA256(input.SHA256); err != nil {
		return normalizedAttachmentInput{}, err
	}
	if err := model.ValidateAttachmentSize(input.SizeBytes); err != nil {
		return normalizedAttachmentInput{}, err
	}
	return normalizedAttachmentInput{
		Path: input.Path, ContentType: contentType, SHA256: input.SHA256, SizeBytes: input.SizeBytes,
	}, nil
}

func attachmentReservationKey(workItemID int64, sha string) string {
	return fmt.Sprintf("attachment-upload:%d:%s", workItemID, sha)
}

func (s *Service) attachmentWorkItem(
	ctx context.Context,
	actor model.User,
	repoID int64,
	number int,
	permission string,
) (workItemContext, model.WorkItem, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, permission)
	if err != nil {
		return workItemContext{}, model.WorkItem{}, err
	}
	if number <= 0 {
		return workItemContext{}, model.WorkItem{}, model.ErrWorkItemNotFound
	}
	item, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, number)
	if err != nil {
		return workItemContext{}, model.WorkItem{}, wrapWorkItemStorage(err)
	}
	return wctx, item, nil
}

func (s *Service) hydrateAttachmentDownload(attachment *model.WorkItemAttachment) {
	url, expiresAt, err := s.signedObjectURL("GET", attachment.SHA256, time.Now().UTC())
	if err != nil {
		return
	}
	attachment.DownloadURL = url
	attachment.DownloadExpiresAt = expiresAt.UTC().Format(time.RFC3339)
}

func (s *Service) hydrateWorkItemAttachments(ctx context.Context, workItemID int64) ([]model.WorkItemAttachment, error) {
	attachments, err := s.store.ListWorkItemAttachments(ctx, workItemID, store.WorkItemAttachmentFilter{})
	if err != nil {
		return nil, wrapWorkItemStorage(err)
	}
	if attachments == nil {
		attachments = []model.WorkItemAttachment{}
	}
	for i := range attachments {
		s.hydrateAttachmentDownload(&attachments[i])
	}
	return attachments, nil
}

// CreateWorkItemAttachmentUploadTarget validates attachment metadata limits
// and work item write RBAC, reserves attachment quota, and returns a presigned
// PUT target using the existing UploadTarget pattern.
func (s *Service) CreateWorkItemAttachmentUploadTarget(
	ctx context.Context,
	actor model.User,
	repoID int64,
	number int,
	input AddWorkItemAttachmentInput,
) (UploadTarget, error) {
	wctx, item, err := s.attachmentWorkItem(ctx, actor, repoID, number, PermissionWorkItemsWrite)
	if err != nil {
		return UploadTarget{}, err
	}
	normalized, err := normalizeAttachmentInput(input)
	if err != nil {
		return UploadTarget{}, err
	}
	now := time.Now().UTC()
	alreadyPresent := false
	info, statErr := s.objects.Stat(ctx, normalized.SHA256)
	switch {
	case statErr == nil:
		if info.SizeBytes != normalized.SizeBytes {
			return UploadTarget{}, model.NewErrorWithDetails("object_conflict", "existing object size does not match requested size", map[string]any{
				"sha256": normalized.SHA256, "existingSizeBytes": info.SizeBytes,
			})
		}
		alreadyPresent = true
	case errors.Is(statErr, objstore.ErrObjectNotFound):
	default:
		return UploadTarget{}, model.NewError("storage_failed", "object storage stat failed")
	}
	if err := s.store.ReserveProjectQuota(ctx, store.ReserveProjectQuotaParams{
		ProjectID: wctx.repo.ProjectID, RepoID: wctx.repo.ID,
		Objects:   []store.QuotaObject{{SHA256: normalized.SHA256, SizeBytes: normalized.SizeBytes}},
		OwnerKind: "attachment", OwnerKey: attachmentReservationKey(item.ID, normalized.SHA256),
		ActorID: actor.ID, Origin: audit.OriginAPI, Operation: "attachment_upload_target", Now: now,
	}); err != nil {
		return UploadTarget{}, wrapQuotaStorageError(err)
	}
	uploadURL, expiresAt, err := s.signedObjectPutURL(normalized.SHA256, normalized.SizeBytes, now)
	if err != nil {
		return UploadTarget{}, model.NewError("storage_failed", "object upload URL signing failed")
	}
	return UploadTarget{
		SHA256: normalized.SHA256, SizeBytes: normalized.SizeBytes,
		UploadURL: uploadURL, ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
		AlreadyPresent: alreadyPresent,
	}, nil
}

// CreateWorkItemAttachment creates immutable attachment metadata after the
// content-addressed object exists, enforcing quota transactionally and
// emitting issue.attachment_added audit evidence.
func (s *Service) CreateWorkItemAttachment(
	ctx context.Context,
	actor model.User,
	repoID int64,
	number int,
	input AddWorkItemAttachmentInput,
	meta RequestMeta,
) (model.WorkItemAttachment, error) {
	wctx, item, err := s.attachmentWorkItem(ctx, actor, repoID, number, PermissionWorkItemsWrite)
	if err != nil {
		return model.WorkItemAttachment{}, err
	}
	normalized, err := normalizeAttachmentInput(input)
	if err != nil {
		return model.WorkItemAttachment{}, err
	}
	info, statErr := s.objects.Stat(ctx, normalized.SHA256)
	switch {
	case statErr == nil:
		if info.SizeBytes != normalized.SizeBytes {
			return model.WorkItemAttachment{}, model.NewErrorWithDetails("object_conflict", "existing object size does not match attachment size", map[string]any{
				"sha256": normalized.SHA256, "existingSizeBytes": info.SizeBytes,
			})
		}
	case errors.Is(statErr, objstore.ErrObjectNotFound):
		return model.WorkItemAttachment{}, model.NewError("attachment_object_missing", "attachment object must be uploaded before metadata is added")
	default:
		return model.WorkItemAttachment{}, model.NewError("storage_failed", "object storage stat failed")
	}
	attachment, err := s.store.CreateWorkItemAttachment(ctx, store.CreateWorkItemAttachmentParams{
		RepoID: wctx.repo.ID, WorkItemID: item.ID, Path: normalized.Path,
		ContentType: normalized.ContentType, SizeBytes: normalized.SizeBytes, SHA256: normalized.SHA256,
		UploadedBy: actor.ID, Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		return model.WorkItemAttachment{}, wrapWorkItemStorage(err)
	}
	s.hydrateAttachmentDownload(&attachment)
	return attachment, nil
}

// ListWorkItemAttachments returns deterministic attachment metadata (path then
// id) with presigned download URLs, optionally filtered.
func (s *Service) ListWorkItemAttachments(
	ctx context.Context,
	actor model.User,
	repoID int64,
	number int,
	filter WorkItemAttachmentListFilter,
) (WorkItemAttachmentListResult, error) {
	_, item, err := s.attachmentWorkItem(ctx, actor, repoID, number, PermissionWorkItemsRead)
	if err != nil {
		return WorkItemAttachmentListResult{}, err
	}
	storeFilter := store.WorkItemAttachmentFilter{}
	if filter.Path != "" {
		if err := model.ValidateAttachmentPath(filter.Path); err != nil {
			return WorkItemAttachmentListResult{}, model.NewError("invalid_request", "attachment path filter is invalid")
		}
		storeFilter.Path = filter.Path
	}
	if filter.ContentType != "" {
		contentType, err := model.NormalizeAttachmentContentType(filter.ContentType)
		if err != nil {
			return WorkItemAttachmentListResult{}, model.NewError("invalid_request", "attachment content_type filter is invalid")
		}
		storeFilter.ContentType = contentType
	}
	if filter.SHA256 != "" {
		if err := model.ValidateSHA256(filter.SHA256); err != nil {
			return WorkItemAttachmentListResult{}, model.NewError("invalid_request", "attachment sha256 filter is invalid")
		}
		storeFilter.SHA256 = filter.SHA256
	}
	attachments, err := s.store.ListWorkItemAttachments(ctx, item.ID, storeFilter)
	if err != nil {
		return WorkItemAttachmentListResult{}, wrapWorkItemStorage(err)
	}
	if attachments == nil {
		attachments = []model.WorkItemAttachment{}
	}
	for i := range attachments {
		s.hydrateAttachmentDownload(&attachments[i])
	}
	return WorkItemAttachmentListResult{WorkItemID: item.ID, Number: item.Number, Attachments: attachments}, nil
}

// GetWorkItemAttachment returns one attachment metadata row with a presigned
// download URL.
func (s *Service) GetWorkItemAttachment(ctx context.Context, actor model.User, repoID int64, number int, attachmentID int64) (model.WorkItemAttachment, error) {
	_, item, err := s.attachmentWorkItem(ctx, actor, repoID, number, PermissionWorkItemsRead)
	if err != nil {
		return model.WorkItemAttachment{}, err
	}
	if attachmentID <= 0 {
		return model.WorkItemAttachment{}, model.ErrAttachmentNotFound
	}
	attachment, err := s.store.GetWorkItemAttachment(ctx, item.ID, attachmentID)
	if err != nil {
		return model.WorkItemAttachment{}, wrapWorkItemStorage(err)
	}
	s.hydrateAttachmentDownload(&attachment)
	return attachment, nil
}

// CreateWorkItemAttachmentDownloadTarget returns a fresh presigned GET target
// for an authorized work item reader.
func (s *Service) CreateWorkItemAttachmentDownloadTarget(ctx context.Context, actor model.User, repoID int64, number int, attachmentID int64) (model.AttachmentDownloadTarget, error) {
	_, item, err := s.attachmentWorkItem(ctx, actor, repoID, number, PermissionWorkItemsRead)
	if err != nil {
		return model.AttachmentDownloadTarget{}, err
	}
	if attachmentID <= 0 {
		return model.AttachmentDownloadTarget{}, model.ErrAttachmentNotFound
	}
	attachment, err := s.store.GetWorkItemAttachment(ctx, item.ID, attachmentID)
	if err != nil {
		return model.AttachmentDownloadTarget{}, wrapWorkItemStorage(err)
	}
	downloadURL, expiresAt, err := s.signedObjectURL("GET", attachment.SHA256, time.Now().UTC())
	if err != nil {
		return model.AttachmentDownloadTarget{}, model.NewError("storage_failed", "object download URL signing failed")
	}
	return model.AttachmentDownloadTarget{
		AttachmentID: attachment.ID, Path: attachment.Path, ContentType: attachment.ContentType,
		SHA256: attachment.SHA256, SizeBytes: attachment.SizeBytes,
		DownloadURL: downloadURL, ExpiresAt: expiresAt.UTC().Format(time.RFC3339),
	}, nil
}

// DeleteWorkItemAttachment removes attachment metadata only, emits audit
// evidence, and leaves the immutable content-addressed object for orphan GC.
func (s *Service) DeleteWorkItemAttachment(
	ctx context.Context,
	actor model.User,
	repoID int64,
	number int,
	attachmentID int64,
	meta RequestMeta,
) (model.WorkItemAttachment, error) {
	wctx, item, err := s.attachmentWorkItem(ctx, actor, repoID, number, PermissionWorkItemsWrite)
	if err != nil {
		return model.WorkItemAttachment{}, err
	}
	if attachmentID <= 0 {
		return model.WorkItemAttachment{}, model.ErrAttachmentNotFound
	}
	deleted, err := s.store.DeleteWorkItemAttachment(ctx, store.DeleteWorkItemAttachmentParams{
		RepoID: wctx.repo.ID, WorkItemID: item.ID, AttachmentID: attachmentID,
		ActorID: actor.ID, Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		return model.WorkItemAttachment{}, wrapWorkItemStorage(err)
	}
	return deleted, nil
}
