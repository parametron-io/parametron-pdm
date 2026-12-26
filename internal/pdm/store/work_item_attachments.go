package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

const workItemAttachmentColumns = `a.id, a.work_item_id, a.repo_id, a.project_id, a.path,
	a.content_type, a.size_bytes, a.sha256, a.uploaded_by, a.created_at`

// WorkItemAttachmentFilter narrows deterministic attachment listing.
type WorkItemAttachmentFilter struct {
	Path        string
	ContentType string
	SHA256      string
}

// CreateWorkItemAttachmentParams carries attachment metadata creation inputs.
type CreateWorkItemAttachmentParams struct {
	RepoID      int64
	WorkItemID  int64
	Path        string
	ContentType string
	SizeBytes   int64
	SHA256      string
	UploadedBy  int64
	Origin      audit.Origin
	IPAddress   string
	Now         time.Time
}

// DeleteWorkItemAttachmentParams carries attachment metadata deletion inputs.
type DeleteWorkItemAttachmentParams struct {
	RepoID       int64
	WorkItemID   int64
	AttachmentID int64
	ActorID      int64
	Origin       audit.Origin
	IPAddress    string
	Now          time.Time
}

func scanWorkItemAttachment(row scanner) (model.WorkItemAttachment, error) {
	var attachment model.WorkItemAttachment
	if err := row.Scan(&attachment.ID, &attachment.WorkItemID, &attachment.RepoID,
		&attachment.ProjectID, &attachment.Path, &attachment.ContentType,
		&attachment.SizeBytes, &attachment.SHA256, &attachment.UploadedBy,
		&attachment.CreatedAt); err != nil {
		return model.WorkItemAttachment{}, err
	}
	return attachment, nil
}

func attachmentFilterWhere(workItemID int64, filter WorkItemAttachmentFilter) (string, []any) {
	query := `a.work_item_id = ?`
	args := []any{workItemID}
	if path := strings.TrimSpace(filter.Path); path != "" {
		query += ` AND a.path = ?`
		args = append(args, path)
	}
	if contentType := strings.TrimSpace(filter.ContentType); contentType != "" {
		query += ` AND a.content_type = ?`
		args = append(args, contentType)
	}
	if sha := strings.TrimSpace(filter.SHA256); sha != "" {
		query += ` AND a.sha256 = ?`
		args = append(args, sha)
	}
	return query, args
}

// ListWorkItemAttachments returns attachment metadata ordered deterministically
// by path then id.
func (s *Store) ListWorkItemAttachments(ctx context.Context, workItemID int64, filter WorkItemAttachmentFilter) ([]model.WorkItemAttachment, error) {
	where, args := attachmentFilterWhere(workItemID, filter)
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+workItemAttachmentColumns+` FROM work_item_attachments a WHERE `+where+` ORDER BY a.path ASC, a.id ASC`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("list work item attachments: %w", err)
	}
	defer rows.Close()
	attachments := make([]model.WorkItemAttachment, 0)
	for rows.Next() {
		attachment, err := scanWorkItemAttachment(rows)
		if err != nil {
			return nil, fmt.Errorf("scan work item attachment: %w", err)
		}
		attachments = append(attachments, attachment)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate work item attachments: %w", err)
	}
	return attachments, nil
}

// GetWorkItemAttachment loads one attachment linked to work item.
func (s *Store) GetWorkItemAttachment(ctx context.Context, workItemID, attachmentID int64) (model.WorkItemAttachment, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+workItemAttachmentColumns+` FROM work_item_attachments a WHERE a.work_item_id = ? AND a.id = ?`,
		workItemID, attachmentID)
	attachment, err := scanWorkItemAttachment(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkItemAttachment{}, model.ErrAttachmentNotFound
		}
		return model.WorkItemAttachment{}, fmt.Errorf("load work item attachment: %w", err)
	}
	return attachment, nil
}

// CreateWorkItemAttachment inserts immutable attachment metadata linked to the
// work item/repository/project, enforces quota in the same transaction, audits
// issue.attachment_added, and releases the matching upload reservation.
func (s *Store) CreateWorkItemAttachment(ctx context.Context, params CreateWorkItemAttachmentParams) (model.WorkItemAttachment, error) {
	if params.WorkItemID <= 0 || params.RepoID <= 0 {
		return model.WorkItemAttachment{}, model.NewError("invalid_request", "work item id and repository id are required")
	}
	if err := model.ValidateAttachmentPath(params.Path); err != nil {
		return model.WorkItemAttachment{}, err
	}
	contentType, err := model.NormalizeAttachmentContentType(params.ContentType)
	if err != nil {
		return model.WorkItemAttachment{}, err
	}
	if err := model.ValidateSHA256(params.SHA256); err != nil {
		return model.WorkItemAttachment{}, err
	}
	if err := model.ValidateAttachmentSize(params.SizeBytes); err != nil {
		return model.WorkItemAttachment{}, err
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	createdAt := formatTimestamp(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WorkItemAttachment{}, fmt.Errorf("begin attachment creation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var number int
	if err := tx.QueryRowContext(ctx, `SELECT number FROM work_items WHERE id = ? AND repo_id = ?`, params.WorkItemID, params.RepoID).Scan(&number); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkItemAttachment{}, model.ErrWorkItemNotFound
		}
		return model.WorkItemAttachment{}, fmt.Errorf("check work item for attachment: %w", err)
	}
	origin := normalizedOrigin(params.Origin)
	projectID, quotaInfo, quotaErr := s.quotaTxCheck(ctx, tx, params.RepoID,
		[]QuotaObject{{SHA256: params.SHA256, SizeBytes: params.SizeBytes}},
		"attachment_upload", params.UploadedBy, "", origin, params.IPAddress, now)
	if quotaErr != nil {
		return model.WorkItemAttachment{}, quotaErr
	}
	if quotaInfo != nil {
		_ = tx.Rollback()
		s.recordQuotaRejection(ctx, *quotaInfo, params.UploadedBy, "", origin, params.IPAddress, now)
		return model.WorkItemAttachment{}, quotaInfo.err()
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO work_item_attachments
		 (work_item_id, repo_id, project_id, path, content_type, size_bytes, sha256, uploaded_by, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		params.WorkItemID, params.RepoID, projectID, params.Path, contentType,
		params.SizeBytes, params.SHA256, params.UploadedBy, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.WorkItemAttachment{}, model.NewError("attachment_exists", "attachment path already exists for this work item")
		}
		return model.WorkItemAttachment{}, fmt.Errorf("insert work item attachment: %w", err)
	}
	attachmentID, err := result.LastInsertId()
	if err != nil {
		return model.WorkItemAttachment{}, fmt.Errorf("resolve attachment id: %w", err)
	}
	reservationKey := fmt.Sprintf("attachment-upload:%d:%s", params.WorkItemID, params.SHA256)
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM storage_quota_reservations WHERE project_id = ? AND owner_key = ?`,
		projectID, reservationKey,
	); err != nil {
		return model.WorkItemAttachment{}, fmt.Errorf("release attachment upload reservation: %w", err)
	}
	if err := audit.Record(ctx, tx, workItemAuditEvent("issue.attachment_added", params.RepoID, params.UploadedBy,
		origin, params.IPAddress, now, map[string]any{
			"workItemId":   params.WorkItemID,
			"number":       number,
			"attachmentId": attachmentID,
			"path":         params.Path,
			"contentType":  contentType,
			"sizeBytes":    params.SizeBytes,
			"sha256":       params.SHA256,
		})); err != nil {
		return model.WorkItemAttachment{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WorkItemAttachment{}, fmt.Errorf("commit attachment creation: %w", err)
	}
	return model.WorkItemAttachment{
		ID: attachmentID, WorkItemID: params.WorkItemID, RepoID: params.RepoID,
		ProjectID: projectID, Path: params.Path, ContentType: contentType,
		SizeBytes: params.SizeBytes, SHA256: params.SHA256, UploadedBy: params.UploadedBy,
		CreatedAt: createdAt,
	}, nil
}

// DeleteWorkItemAttachment removes attachment metadata only (the immutable
// object remains until orphan GC) and audits issue.attachment_deleted.
func (s *Store) DeleteWorkItemAttachment(ctx context.Context, params DeleteWorkItemAttachmentParams) (model.WorkItemAttachment, error) {
	if params.WorkItemID <= 0 || params.RepoID <= 0 || params.AttachmentID <= 0 {
		return model.WorkItemAttachment{}, model.ErrAttachmentNotFound
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WorkItemAttachment{}, fmt.Errorf("begin attachment deletion transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var attachment model.WorkItemAttachment
	if err := tx.QueryRowContext(ctx,
		`SELECT `+workItemAttachmentColumns+`
		 FROM work_item_attachments a JOIN work_items w ON w.id = a.work_item_id
		 WHERE a.id = ? AND a.work_item_id = ? AND a.repo_id = ? AND w.repo_id = ?`,
		params.AttachmentID, params.WorkItemID, params.RepoID, params.RepoID,
	).Scan(&attachment.ID, &attachment.WorkItemID, &attachment.RepoID, &attachment.ProjectID,
		&attachment.Path, &attachment.ContentType, &attachment.SizeBytes, &attachment.SHA256,
		&attachment.UploadedBy, &attachment.CreatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkItemAttachment{}, model.ErrAttachmentNotFound
		}
		return model.WorkItemAttachment{}, fmt.Errorf("load attachment for deletion: %w", err)
	}
	var number int
	if err := tx.QueryRowContext(ctx, `SELECT number FROM work_items WHERE id = ?`, params.WorkItemID).Scan(&number); err != nil {
		return model.WorkItemAttachment{}, fmt.Errorf("load attachment work item number: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM work_item_attachments WHERE id = ?`, params.AttachmentID); err != nil {
		return model.WorkItemAttachment{}, fmt.Errorf("delete work item attachment: %w", err)
	}
	origin := normalizedOrigin(params.Origin)
	if err := audit.Record(ctx, tx, workItemAuditEvent("issue.attachment_deleted", params.RepoID, params.ActorID,
		origin, params.IPAddress, now, map[string]any{
			"workItemId":   params.WorkItemID,
			"number":       number,
			"attachmentId": attachment.ID,
			"path":         attachment.Path,
			"contentType":  attachment.ContentType,
			"sizeBytes":    attachment.SizeBytes,
			"sha256":       attachment.SHA256,
		})); err != nil {
		return model.WorkItemAttachment{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WorkItemAttachment{}, fmt.Errorf("commit attachment deletion: %w", err)
	}
	return attachment, nil
}
