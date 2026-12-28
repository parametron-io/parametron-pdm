package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

const workItemColumns = `id, repo_id, number, kind, issue_type_slug, title, body, state, author_id,
	source_branch, target_branch, head_sha, labels_json, created_at, updated_at, closed_at`

// WorkItemListFilter narrows deterministic work item listing.
type WorkItemListFilter struct {
	Kind                  string
	State                 string
	IssueTypeSlug         string
	HasAttachments        *bool
	AttachmentPath        string
	AttachmentContentType string
}

// CreateWorkItemParams carries inputs for creating one issue/PR core row.
type CreateWorkItemParams struct {
	RepoID        int64
	Kind          string
	IssueTypeSlug string
	Title         string
	Body          string
	State         string
	AuthorID      int64
	Labels        []string
	Fields        map[string]json.RawMessage
	SourceBranch  string
	TargetBranch  string
	HeadSHA       string
	Origin        audit.Origin
	IPAddress     string
	Now           time.Time
}

func normalizedOrigin(origin audit.Origin) audit.Origin {
	switch origin {
	case audit.OriginStudio, audit.OriginRunner, audit.OriginAPI:
		return origin
	default:
		return audit.OriginAPI
	}
}

func workItemAuditEvent(action string, repoID, actorID int64, origin audit.Origin, ipAddress string, now time.Time, metadata map[string]any) audit.Event {
	return audit.Event{
		Action:    action,
		ActorID:   optionalActorID(actorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(repoID),
		Origin:    normalizedOrigin(origin),
		IPAddress: ipAddress,
		Metadata:  metadata,
		CreatedAt: now,
	}
}

// CreateWorkItem inserts one repository-scoped work item with deterministic
// per-repository numbering, metadata values, labels, and issue.opened audit.
func (s *Store) CreateWorkItem(ctx context.Context, params CreateWorkItemParams) (model.WorkItem, error) {
	if params.RepoID <= 0 || params.AuthorID <= 0 {
		return model.WorkItem{}, model.NewError("invalid_request", "repository id and author id are required")
	}
	if params.Kind != "issue" && params.Kind != "pr" {
		return model.WorkItem{}, model.NewError("invalid_request", "kind must be issue or pr")
	}
	state := strings.TrimSpace(params.State)
	if state == "" {
		state = "open"
	}
	switch state {
	case "open", "closed", "released":
	default:
		return model.WorkItem{}, model.NewError("invalid_work_item_state", "work item state must be open, closed, or released")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	createdAt := formatTimestamp(now)
	labels := sortedUniqueStrings(params.Labels)
	labelsJSON, err := json.Marshal(labels)
	if err != nil {
		return model.WorkItem{}, fmt.Errorf("encode work item labels: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WorkItem{}, fmt.Errorf("begin work item transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var found int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM repositories WHERE id = ?`, params.RepoID).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkItem{}, model.ErrNotFound
		}
		return model.WorkItem{}, fmt.Errorf("check repository for work item: %w", err)
	}
	var maxNumber sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(number) FROM work_items WHERE repo_id = ?`, params.RepoID).Scan(&maxNumber); err != nil {
		return model.WorkItem{}, fmt.Errorf("resolve next work item number: %w", err)
	}
	number := int(maxNumber.Int64) + 1

	var closedAtArg any
	if state == "closed" {
		closedAtArg = createdAt
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO work_items (repo_id, number, kind, issue_type_slug, title, body, state, author_id,
		        source_branch, target_branch, head_sha, labels_json, created_at, updated_at, closed_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		params.RepoID, number, params.Kind, params.IssueTypeSlug, params.Title, params.Body, state, params.AuthorID,
		params.SourceBranch, params.TargetBranch, params.HeadSHA, string(labelsJSON), createdAt, createdAt, closedAtArg,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.WorkItem{}, model.NewError("conflict", "work item number allocation conflicted")
		}
		return model.WorkItem{}, fmt.Errorf("insert work item: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.WorkItem{}, fmt.Errorf("resolve work item id: %w", err)
	}
	fieldKeys := sortedRawFieldKeys(params.Fields)
	for _, key := range fieldKeys {
		raw := params.Fields[key]
		if !json.Valid(raw) {
			return model.WorkItem{}, model.NewError("invalid_work_item_fields", "metadata value is not valid JSON")
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO work_item_metadata_values (work_item_id, field_key, value_json, updated_at) VALUES (?, ?, ?, ?)`,
			id, key, string(raw), createdAt,
		); err != nil {
			return model.WorkItem{}, fmt.Errorf("insert work item metadata value: %w", err)
		}
	}
	openedAction := "issue.opened"
	openedMetadata := map[string]any{
		"workItemId":    id,
		"number":        number,
		"kind":          params.Kind,
		"issueTypeSlug": params.IssueTypeSlug,
		"title":         params.Title,
		"state":         state,
		"labels":        labels,
		"fieldKeys":     fieldKeys,
	}
	if params.Kind == "pr" {
		openedAction = "pr.opened"
		openedMetadata["sourceBranch"] = params.SourceBranch
		openedMetadata["targetBranch"] = params.TargetBranch
		openedMetadata["headSha"] = params.HeadSHA
	}
	if err := audit.Record(ctx, tx, workItemAuditEvent(openedAction, params.RepoID, params.AuthorID,
		params.Origin, params.IPAddress, now, openedMetadata)); err != nil {
		return model.WorkItem{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WorkItem{}, fmt.Errorf("commit work item creation: %w", err)
	}
	fieldsCopy := make(map[string]json.RawMessage, len(params.Fields))
	for key, raw := range params.Fields {
		fieldsCopy[key] = append(json.RawMessage(nil), raw...)
	}
	var closedAt *string
	if state == "closed" {
		value := createdAt
		closedAt = &value
	}
	return model.WorkItem{
		ID: id, RepoID: params.RepoID, Number: number, Kind: params.Kind,
		IssueTypeSlug: params.IssueTypeSlug, Title: params.Title, Body: params.Body, State: state,
		AuthorID: params.AuthorID, SourceBranch: params.SourceBranch, TargetBranch: params.TargetBranch,
		HeadSHA: params.HeadSHA, Labels: labels, Fields: fieldsCopy,
		LinkedPaths: []string{}, Attachments: []model.WorkItemAttachment{}, Relations: []model.WorkItemRelation{},
		CreatedAt: createdAt, UpdatedAt: createdAt, ClosedAt: closedAt,
	}, nil
}

// GetWorkItemByNumber loads one repository work item core row.
func (s *Store) GetWorkItemByNumber(ctx context.Context, repoID int64, number int) (model.WorkItem, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+workItemColumns+` FROM work_items WHERE repo_id = ? AND number = ?`, repoID, number,
	)
	item, err := scanWorkItem(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkItem{}, model.ErrWorkItemNotFound
		}
		return model.WorkItem{}, fmt.Errorf("load work item: %w", err)
	}
	return item, nil
}

// GetWorkItemByID loads one work item core row by id.
func (s *Store) GetWorkItemByID(ctx context.Context, id int64) (model.WorkItem, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+workItemColumns+` FROM work_items WHERE id = ?`, id)
	item, err := scanWorkItem(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkItem{}, model.ErrWorkItemNotFound
		}
		return model.WorkItem{}, fmt.Errorf("load work item: %w", err)
	}
	return item, nil
}

// ListWorkItems returns repository work items ordered deterministically by number.
func (s *Store) ListWorkItems(ctx context.Context, repoID int64, filter WorkItemListFilter) ([]model.WorkItem, error) {
	query := `SELECT ` + workItemColumns + ` FROM work_items WHERE repo_id = ?`
	args := []any{repoID}
	if filter.Kind != "" {
		query += ` AND kind = ?`
		args = append(args, filter.Kind)
	}
	if filter.State != "" {
		query += ` AND state = ?`
		args = append(args, filter.State)
	}
	if filter.IssueTypeSlug != "" {
		query += ` AND issue_type_slug = ?`
		args = append(args, filter.IssueTypeSlug)
	}
	if filter.HasAttachments != nil {
		if *filter.HasAttachments {
			query += ` AND EXISTS (SELECT 1 FROM work_item_attachments a WHERE a.work_item_id = work_items.id)`
		} else {
			query += ` AND NOT EXISTS (SELECT 1 FROM work_item_attachments a WHERE a.work_item_id = work_items.id)`
		}
	}
	if filter.AttachmentPath != "" {
		query += ` AND EXISTS (SELECT 1 FROM work_item_attachments a WHERE a.work_item_id = work_items.id AND a.path = ?)`
		args = append(args, filter.AttachmentPath)
	}
	if filter.AttachmentContentType != "" {
		query += ` AND EXISTS (SELECT 1 FROM work_item_attachments a WHERE a.work_item_id = work_items.id AND a.content_type = ?)`
		args = append(args, filter.AttachmentContentType)
	}
	query += ` ORDER BY number ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list work items: %w", err)
	}
	defer rows.Close()
	items := make([]model.WorkItem, 0)
	for rows.Next() {
		item, err := scanWorkItem(rows)
		if err != nil {
			return nil, fmt.Errorf("scan work item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate work items: %w", err)
	}
	return items, nil
}

func scanWorkItem(row scanner) (model.WorkItem, error) {
	var item model.WorkItem
	var labelsJSON string
	var closedAt sql.NullString
	if err := row.Scan(
		&item.ID, &item.RepoID, &item.Number, &item.Kind, &item.IssueTypeSlug, &item.Title, &item.Body,
		&item.State, &item.AuthorID, &item.SourceBranch, &item.TargetBranch, &item.HeadSHA,
		&labelsJSON, &item.CreatedAt, &item.UpdatedAt, &closedAt,
	); err != nil {
		return model.WorkItem{}, err
	}
	if strings.TrimSpace(labelsJSON) != "" {
		if err := json.Unmarshal([]byte(labelsJSON), &item.Labels); err != nil {
			return model.WorkItem{}, fmt.Errorf("decode work item labels: %w", err)
		}
	}
	if item.Labels == nil {
		item.Labels = []string{}
	}
	if closedAt.Valid {
		value := closedAt.String
		item.ClosedAt = &value
	}
	item.LinkedPaths = []string{}
	item.Attachments = []model.WorkItemAttachment{}
	item.Relations = []model.WorkItemRelation{}
	return item, nil
}

// ListWorkItemMetadataValues returns typed field values keyed by field key.
func (s *Store) ListWorkItemMetadataValues(ctx context.Context, workItemID int64) (map[string]json.RawMessage, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT field_key, value_json FROM work_item_metadata_values WHERE work_item_id = ? ORDER BY field_key ASC`,
		workItemID,
	)
	if err != nil {
		return nil, fmt.Errorf("list work item metadata values: %w", err)
	}
	defer rows.Close()
	values := map[string]json.RawMessage{}
	for rows.Next() {
		var key, raw string
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, fmt.Errorf("scan work item metadata value: %w", err)
		}
		values[key] = json.RawMessage(raw)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate work item metadata values: %w", err)
	}
	return values, nil
}

// UpdateWorkItemParams carries one work item update transaction.
type UpdateWorkItemParams struct {
	WorkItemID int64
	RepoID     int64
	Number     int
	Title      string
	Body       string
	State      string
	Labels     []string
	Fields     map[string]json.RawMessage
	ClosedAt   *string
	UpdatedAt  time.Time
	Events     []audit.Event
	// MergeIntentID, when non-zero, marks the workflow stage of that prepared
	// merge intent in the same transaction as the work item/audit writes.
	MergeIntentID int64
}

// UpdateWorkItem updates core fields, replaces typed metadata values, and
// records provided audit/domain events in one transaction.
func (s *Store) UpdateWorkItem(ctx context.Context, params UpdateWorkItemParams) error {
	if params.WorkItemID <= 0 || params.RepoID <= 0 {
		return model.NewError("invalid_request", "work item id and repository id are required")
	}
	now := params.UpdatedAt
	if now.IsZero() {
		now = timeNow()
	}
	labels := sortedUniqueStrings(params.Labels)
	labelsJSON, err := json.Marshal(labels)
	if err != nil {
		return fmt.Errorf("encode work item labels: %w", err)
	}
	updatedAt := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin work item update transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`UPDATE work_items SET title = ?, body = ?, state = ?, labels_json = ?, updated_at = ?, closed_at = ?
		 WHERE id = ? AND repo_id = ?`,
		params.Title, params.Body, params.State, string(labelsJSON), updatedAt, nullableStringValue(params.ClosedAt),
		params.WorkItemID, params.RepoID,
	)
	if err != nil {
		return fmt.Errorf("update work item: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve updated work item rows: %w", err)
	}
	if affected == 0 {
		return model.ErrWorkItemNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM work_item_metadata_values WHERE work_item_id = ?`, params.WorkItemID); err != nil {
		return fmt.Errorf("clear work item metadata values: %w", err)
	}
	for _, key := range sortedRawFieldKeys(params.Fields) {
		raw := params.Fields[key]
		if !json.Valid(raw) {
			return model.NewError("invalid_work_item_fields", "metadata value is not valid JSON")
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO work_item_metadata_values (work_item_id, field_key, value_json, updated_at) VALUES (?, ?, ?, ?)`,
			params.WorkItemID, key, string(raw), updatedAt,
		); err != nil {
			return fmt.Errorf("insert work item metadata value: %w", err)
		}
	}
	for _, event := range params.Events {
		if err := audit.Record(ctx, tx, event); err != nil {
			return err
		}
	}
	if params.MergeIntentID > 0 {
		if err := markMergeIntentStageTx(ctx, tx, params.MergeIntentID, "workflow", updatedAt); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit work item update: %w", err)
	}
	return nil
}

func nullableStringValue(value *string) any {
	if value == nil || *value == "" {
		return nil
	}
	return *value
}

// AddWorkItemCommentParams carries inputs for adding one comment.
type AddWorkItemCommentParams struct {
	RepoID     int64
	WorkItemID int64
	AuthorID   int64
	Body       string
	Origin     audit.Origin
	IPAddress  string
	Now        time.Time
}

// AddWorkItemComment inserts a comment and issue.comment_added audit event.
func (s *Store) AddWorkItemComment(ctx context.Context, params AddWorkItemCommentParams) (model.WorkItemComment, error) {
	if params.WorkItemID <= 0 || params.AuthorID <= 0 {
		return model.WorkItemComment{}, model.NewError("invalid_request", "work item id and author id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	createdAt := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WorkItemComment{}, fmt.Errorf("begin comment transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var number int
	if err := tx.QueryRowContext(ctx, `SELECT number FROM work_items WHERE id = ? AND repo_id = ?`, params.WorkItemID, params.RepoID).Scan(&number); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkItemComment{}, model.ErrWorkItemNotFound
		}
		return model.WorkItemComment{}, fmt.Errorf("check work item for comment: %w", err)
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO work_item_comments (work_item_id, author_id, body, created_at) VALUES (?, ?, ?, ?)`,
		params.WorkItemID, params.AuthorID, params.Body, createdAt,
	)
	if err != nil {
		return model.WorkItemComment{}, fmt.Errorf("insert comment: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.WorkItemComment{}, fmt.Errorf("resolve comment id: %w", err)
	}
	var username string
	if err := tx.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, params.AuthorID).Scan(&username); err != nil {
		return model.WorkItemComment{}, fmt.Errorf("load comment author: %w", err)
	}
	if err := audit.Record(ctx, tx, workItemAuditEvent("issue.comment_added", params.RepoID, params.AuthorID,
		params.Origin, params.IPAddress, now, map[string]any{
			"workItemId": params.WorkItemID,
			"number":     number,
			"commentId":  id,
		})); err != nil {
		return model.WorkItemComment{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WorkItemComment{}, fmt.Errorf("commit comment: %w", err)
	}
	return model.WorkItemComment{
		ID: id, WorkItemID: params.WorkItemID, AuthorID: params.AuthorID,
		AuthorUsername: username, Body: params.Body, CreatedAt: createdAt,
	}, nil
}

// ListWorkItemComments lists comments ordered by ascending id.
func (s *Store) ListWorkItemComments(ctx context.Context, workItemID int64) ([]model.WorkItemComment, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.id, c.work_item_id, c.author_id, u.username, c.body, c.created_at
		 FROM work_item_comments c JOIN users u ON u.id = c.author_id
		 WHERE c.work_item_id = ? ORDER BY c.id ASC`, workItemID,
	)
	if err != nil {
		return nil, fmt.Errorf("list work item comments: %w", err)
	}
	defer rows.Close()
	comments := make([]model.WorkItemComment, 0)
	for rows.Next() {
		var comment model.WorkItemComment
		if err := rows.Scan(&comment.ID, &comment.WorkItemID, &comment.AuthorID, &comment.AuthorUsername, &comment.Body, &comment.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan work item comment: %w", err)
		}
		comments = append(comments, comment)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate work item comments: %w", err)
	}
	return comments, nil
}

// AddWorkItemRelationParams carries inputs for adding a typed relation.
type AddWorkItemRelationParams struct {
	RepoID       int64
	SrcItemID    int64
	DstItemID    int64
	SrcNumber    int
	DstNumber    int
	RelationType string
	ActorID      int64
	Origin       audit.Origin
	IPAddress    string
	Now          time.Time
}

// AddWorkItemRelation inserts one relation and issue.relation_added audit.
func (s *Store) AddWorkItemRelation(ctx context.Context, params AddWorkItemRelationParams) (model.WorkItemRelation, error) {
	if params.RepoID <= 0 || params.SrcItemID <= 0 || params.DstItemID <= 0 {
		return model.WorkItemRelation{}, model.NewError("invalid_request", "repository and work item ids are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	createdAt := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WorkItemRelation{}, fmt.Errorf("begin relation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`INSERT INTO work_item_relations (src_item_id, dst_item_id, relation_type, created_at) VALUES (?, ?, ?, ?)`,
		params.SrcItemID, params.DstItemID, params.RelationType, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.WorkItemRelation{}, model.ErrRelationExists
		}
		return model.WorkItemRelation{}, fmt.Errorf("insert work item relation: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.WorkItemRelation{}, fmt.Errorf("resolve relation id: %w", err)
	}
	if err := audit.Record(ctx, tx, workItemAuditEvent("issue.relation_added", params.RepoID, params.ActorID,
		params.Origin, params.IPAddress, now, map[string]any{
			"relationId":   id,
			"relationType": params.RelationType,
			"srcItemId":    params.SrcItemID,
			"dstItemId":    params.DstItemID,
			"srcNumber":    params.SrcNumber,
			"dstNumber":    params.DstNumber,
		})); err != nil {
		return model.WorkItemRelation{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WorkItemRelation{}, fmt.Errorf("commit relation: %w", err)
	}
	return model.WorkItemRelation{
		ID: id, SrcItemID: params.SrcItemID, DstItemID: params.DstItemID,
		SrcNumber: params.SrcNumber, DstNumber: params.DstNumber,
		RelationType: params.RelationType, CreatedAt: createdAt,
	}, nil
}

// RemoveWorkItemRelationParams carries inputs for removing a typed relation.
type RemoveWorkItemRelationParams struct {
	RepoID       int64
	SrcItemID    int64
	DstItemID    int64
	SrcNumber    int
	DstNumber    int
	RelationType string
	ActorID      int64
	Origin       audit.Origin
	IPAddress    string
	Now          time.Time
}

// RemoveWorkItemRelation deletes one relation and records issue.relation_removed.
func (s *Store) RemoveWorkItemRelation(ctx context.Context, params RemoveWorkItemRelationParams) (model.WorkItemRelation, error) {
	if params.RepoID <= 0 || params.SrcItemID <= 0 || params.DstItemID <= 0 {
		return model.WorkItemRelation{}, model.NewError("invalid_request", "repository and work item ids are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WorkItemRelation{}, fmt.Errorf("begin relation removal transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var id int64
	var createdAt string
	err = tx.QueryRowContext(ctx,
		`SELECT id, created_at FROM work_item_relations WHERE src_item_id = ? AND dst_item_id = ? AND relation_type = ?`,
		params.SrcItemID, params.DstItemID, params.RelationType,
	).Scan(&id, &createdAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkItemRelation{}, model.ErrRelationNotFound
		}
		return model.WorkItemRelation{}, fmt.Errorf("load work item relation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM work_item_relations WHERE id = ?`, id); err != nil {
		return model.WorkItemRelation{}, fmt.Errorf("delete work item relation: %w", err)
	}
	if err := audit.Record(ctx, tx, workItemAuditEvent("issue.relation_removed", params.RepoID, params.ActorID,
		params.Origin, params.IPAddress, now, map[string]any{
			"relationId":   id,
			"relationType": params.RelationType,
			"srcItemId":    params.SrcItemID,
			"dstItemId":    params.DstItemID,
			"srcNumber":    params.SrcNumber,
			"dstNumber":    params.DstNumber,
		})); err != nil {
		return model.WorkItemRelation{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WorkItemRelation{}, fmt.Errorf("commit relation removal: %w", err)
	}
	return model.WorkItemRelation{
		ID: id, SrcItemID: params.SrcItemID, DstItemID: params.DstItemID,
		SrcNumber: params.SrcNumber, DstNumber: params.DstNumber,
		RelationType: params.RelationType, CreatedAt: createdAt,
	}, nil
}

// ListWorkItemRelations returns all relations touching one work item ordered
// deterministically by relation type, source number, target number, id.
func (s *Store) ListWorkItemRelations(ctx context.Context, workItemID int64) ([]model.WorkItemRelation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT r.id, r.src_item_id, r.dst_item_id, src.number, dst.number, r.relation_type, r.created_at
		 FROM work_item_relations r
		 JOIN work_items src ON src.id = r.src_item_id
		 JOIN work_items dst ON dst.id = r.dst_item_id
		 WHERE r.src_item_id = ? OR r.dst_item_id = ?
		 ORDER BY r.relation_type ASC, src.number ASC, dst.number ASC, r.id ASC`,
		workItemID, workItemID,
	)
	if err != nil {
		return nil, fmt.Errorf("list work item relations: %w", err)
	}
	defer rows.Close()
	relations := make([]model.WorkItemRelation, 0)
	for rows.Next() {
		var relation model.WorkItemRelation
		if err := rows.Scan(
			&relation.ID, &relation.SrcItemID, &relation.DstItemID,
			&relation.SrcNumber, &relation.DstNumber, &relation.RelationType, &relation.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan work item relation: %w", err)
		}
		relations = append(relations, relation)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate work item relations: %w", err)
	}
	return relations, nil
}

// ListRepoRelationEdges returns all directed edges of one relation type in a
// repository for cycle checks.
func (s *Store) ListRepoRelationEdges(ctx context.Context, repoID int64, relationType string) ([]model.WorkItemRelation, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT r.src_item_id, r.dst_item_id FROM work_item_relations r
		 JOIN work_items src ON src.id = r.src_item_id
		 JOIN work_items dst ON dst.id = r.dst_item_id
		 WHERE r.relation_type = ? AND src.repo_id = ? AND dst.repo_id = ?
		 ORDER BY r.src_item_id ASC, r.dst_item_id ASC`, relationType, repoID, repoID,
	)
	if err != nil {
		return nil, fmt.Errorf("list repository relation edges: %w", err)
	}
	defer rows.Close()
	edges := make([]model.WorkItemRelation, 0)
	for rows.Next() {
		var edge model.WorkItemRelation
		if err := rows.Scan(&edge.SrcItemID, &edge.DstItemID); err != nil {
			return nil, fmt.Errorf("scan repository relation edge: %w", err)
		}
		edge.RelationType = relationType
		edges = append(edges, edge)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate repository relation edges: %w", err)
	}
	return edges, nil
}

// ReplaceWorkItemLinkedPathsParams carries linked-path replacement inputs.
type ReplaceWorkItemLinkedPathsParams struct {
	RepoID     int64
	WorkItemID int64
	Number     int
	Paths      []string
	ActorID    int64
	Origin     audit.Origin
	IPAddress  string
	Now        time.Time
}

// ReplaceWorkItemLinkedPaths replaces all linked repository paths for an item
// and records issue.linked_paths_updated.
func (s *Store) ReplaceWorkItemLinkedPaths(ctx context.Context, params ReplaceWorkItemLinkedPathsParams) ([]string, error) {
	if params.WorkItemID <= 0 || params.RepoID <= 0 {
		return nil, model.NewError("invalid_request", "work item id and repository id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	paths := sortedUniqueStrings(params.Paths)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin linked paths transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var number int
	if err := tx.QueryRowContext(ctx, `SELECT number FROM work_items WHERE id = ? AND repo_id = ?`, params.WorkItemID, params.RepoID).Scan(&number); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.ErrWorkItemNotFound
		}
		return nil, fmt.Errorf("check work item for linked paths: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM work_item_linked_paths WHERE work_item_id = ?`, params.WorkItemID); err != nil {
		return nil, fmt.Errorf("clear linked paths: %w", err)
	}
	for _, path := range paths {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO work_item_linked_paths (work_item_id, file_path) VALUES (?, ?)`, params.WorkItemID, path,
		); err != nil {
			return nil, fmt.Errorf("insert linked path: %w", err)
		}
	}
	if err := audit.Record(ctx, tx, workItemAuditEvent("issue.linked_paths_updated", params.RepoID, params.ActorID,
		params.Origin, params.IPAddress, now, map[string]any{
			"workItemId": params.WorkItemID,
			"number":     number,
			"paths":      paths,
		})); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit linked paths: %w", err)
	}
	return paths, nil
}

// ListWorkItemLinkedPaths lists linked repository paths ordered lexically.
func (s *Store) ListWorkItemLinkedPaths(ctx context.Context, workItemID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT file_path FROM work_item_linked_paths WHERE work_item_id = ? ORDER BY file_path ASC`, workItemID,
	)
	if err != nil {
		return nil, fmt.Errorf("list work item linked paths: %w", err)
	}
	defer rows.Close()
	paths := make([]string, 0)
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, fmt.Errorf("scan work item linked path: %w", err)
		}
		paths = append(paths, path)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate work item linked paths: %w", err)
	}
	return paths, nil
}

func sortedRawFieldKeys(fields map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedUniqueStrings(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	sorted := append([]string{}, values...)
	sort.Strings(sorted)
	unique := make([]string, 0, len(sorted))
	for i, value := range sorted {
		if i > 0 && sorted[i-1] == value {
			continue
		}
		unique = append(unique, value)
	}
	return unique
}
