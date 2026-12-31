package service_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/url"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/service"
)

func attachmentDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func uploadAttachmentViaTarget(t *testing.T, fx fixture, actor model.User, repoID int64, number int, input service.AddWorkItemAttachmentInput, content []byte) service.UploadTarget {
	t.Helper()
	target, err := fx.service.CreateWorkItemAttachmentUploadTarget(context.Background(), actor, repoID, number, input)
	if err != nil {
		t.Fatalf("CreateWorkItemAttachmentUploadTarget: %v", err)
	}
	parsed, err := url.Parse(target.UploadURL)
	if err != nil {
		t.Fatalf("parse upload url %q: %v", target.UploadURL, err)
	}
	query := parsed.Query()
	if _, err := fx.service.PutObject(context.Background(), target.SHA256, query.Get("size"), query.Get("expires"), query.Get("signature"), bytes.NewReader(content)); err != nil {
		t.Fatalf("PutObject attachment: %v", err)
	}
	return target
}

func TestWorkItemAttachmentsUploadDownloadQuotaGCAndFilters(t *testing.T) {
	fx, owner, alice, bob, dave, repo := workItemFixture(t)
	ctx := context.Background()
	issue, err := fx.service.CreateIssue(ctx, alice, repo.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "Attachment issue",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	quota := int64(1024 * 1024)
	if _, err := fx.service.UpdateProjectStorageQuota(ctx, owner, "work", &quota, apiMeta()); err != nil {
		t.Fatalf("UpdateProjectStorageQuota: %v", err)
	}
	contentA := []byte("spec attachment content\n")
	digestA := attachmentDigest(contentA)
	contentB := []byte("notes attachment content\n")
	digestB := attachmentDigest(contentB)

	// Upload target reserves quota, PUT uploads content, add finalizes durable metadata.
	target := uploadAttachmentViaTarget(t, fx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "docs/spec.txt", ContentType: "text/plain; charset=utf-8",
		SHA256: digestA, SizeBytes: int64(len(contentA)),
	}, contentA)
	if target.SHA256 != digestA || target.SizeBytes != int64(len(contentA)) || target.AlreadyPresent ||
		!strings.Contains(target.UploadURL, "/api/v1/objects/"+digestA) {
		t.Fatalf("unexpected attachment upload target: %+v", target)
	}
	usage, err := fx.service.GetProjectStorageQuota(ctx, owner, "work")
	if err != nil || usage.UsedBytes != 0 || usage.ReservedBytes != int64(len(contentA)) {
		t.Fatalf("usage after upload target = %+v err=%v", usage, err)
	}
	attachmentA, err := fx.service.CreateWorkItemAttachment(ctx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "docs/spec.txt", ContentType: "text/plain; charset=utf-8",
		SHA256: digestA, SizeBytes: int64(len(contentA)),
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateWorkItemAttachment first: %v", err)
	}
	if attachmentA.ID == 0 || attachmentA.WorkItemID != issue.ID || attachmentA.RepoID != repo.ID ||
		attachmentA.ProjectID <= 0 ||
		attachmentA.Path != "docs/spec.txt" || attachmentA.ContentType != "text/plain" ||
		attachmentA.SizeBytes != int64(len(contentA)) || attachmentA.SHA256 != digestA ||
		attachmentA.UploadedBy != alice.ID || attachmentA.CreatedAt == "" ||
		attachmentA.DownloadURL == "" || attachmentA.DownloadExpiresAt == "" {
		t.Fatalf("unexpected attachment A: %+v", attachmentA)
	}
	usage, err = fx.service.GetProjectStorageQuota(ctx, owner, "work")
	if err != nil || usage.UsedBytes != int64(len(contentA)) || usage.ReservedBytes != 0 {
		t.Fatalf("usage after attachment add = %+v err=%v", usage, err)
	}
	// Reserved quota rows are released when durable metadata is created.
	var reservationCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_quota_reservations WHERE owner_kind = 'attachment'`).Scan(&reservationCount); err != nil || reservationCount != 0 {
		t.Fatalf("attachment reservation count = %d err=%v", reservationCount, err)
	}

	// Adding another path with the same digest is already present and does not double count quota.
	targetCopy := uploadAttachmentViaTarget(t, fx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "a-notes.txt", ContentType: "text/plain", SHA256: digestA, SizeBytes: int64(len(contentA)),
	}, contentA)
	if !targetCopy.AlreadyPresent {
		t.Fatalf("second path same digest target AlreadyPresent=false: %+v", targetCopy)
	}
	attachmentCopy, err := fx.service.CreateWorkItemAttachment(ctx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "a-notes.txt", ContentType: "text/plain", SHA256: digestA, SizeBytes: int64(len(contentA)),
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateWorkItemAttachment copy: %v", err)
	}
	usage, err = fx.service.GetProjectStorageQuota(ctx, owner, "work")
	if err != nil || usage.UsedBytes != int64(len(contentA)) {
		t.Fatalf("distinct digest quota usage = %+v err=%v", usage, err)
	}
	// Add a second digest attachment and verify deterministic ordering path ASC, id ASC.
	uploadAttachmentViaTarget(t, fx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "z/last.md", ContentType: "text/markdown", SHA256: digestB, SizeBytes: int64(len(contentB)),
	}, contentB)
	attachmentB, err := fx.service.CreateWorkItemAttachment(ctx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "z/last.md", ContentType: "text/markdown", SHA256: digestB, SizeBytes: int64(len(contentB)),
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateWorkItemAttachment B: %v", err)
	}
	usage, err = fx.service.GetProjectStorageQuota(ctx, owner, "work")
	if err != nil || usage.UsedBytes != int64(len(contentA)+len(contentB)) {
		t.Fatalf("quota usage two digests = %+v err=%v", usage, err)
	}

	list, err := fx.service.ListWorkItemAttachments(ctx, bob, repo.ID, 1, service.WorkItemAttachmentListFilter{})
	if err != nil || list.WorkItemID != issue.ID || list.Number != 1 || len(list.Attachments) != 3 {
		t.Fatalf("ListWorkItemAttachments = %+v err=%v", list, err)
	}
	if list.Attachments[0].Path != "a-notes.txt" || list.Attachments[1].Path != "docs/spec.txt" || list.Attachments[2].Path != "z/last.md" {
		t.Fatalf("attachments not ordered path ascending: %+v", list.Attachments)
	}
	filtered, err := fx.service.ListWorkItemAttachments(ctx, bob, repo.ID, 1, service.WorkItemAttachmentListFilter{
		ContentType: "text/markdown; charset=utf-8", SHA256: digestB,
	})
	if err != nil || len(filtered.Attachments) != 1 || filtered.Attachments[0].ID != attachmentB.ID {
		t.Fatalf("filtered attachments = %+v err=%v", filtered, err)
	}
	pathFiltered, err := fx.service.ListWorkItemAttachments(ctx, bob, repo.ID, 1, service.WorkItemAttachmentListFilter{Path: "docs/spec.txt"})
	if err != nil || len(pathFiltered.Attachments) != 1 || pathFiltered.Attachments[0].ID != attachmentA.ID {
		t.Fatalf("path filtered attachments = %+v err=%v", pathFiltered, err)
	}
	got, err := fx.service.GetWorkItemAttachment(ctx, bob, repo.ID, 1, attachmentA.ID)
	if err != nil || got.ID != attachmentA.ID || got.DownloadURL == "" {
		t.Fatalf("GetWorkItemAttachment = %+v err=%v", got, err)
	}

	// Hydrated WorkItem responses expose deterministic attachment metadata and filters.
	hydrated, err := fx.service.GetWorkItem(ctx, bob, repo.ID, 1)
	if err != nil || len(hydrated.Attachments) != 3 || hydrated.Attachments[0].Path != "a-notes.txt" {
		t.Fatalf("hydrated work item attachments = %+v err=%v", hydrated.Attachments, err)
	}
	hasTrue := true
	hasFalse := false
	withAttachments, err := fx.service.ListWorkItems(ctx, bob, repo.ID, service.WorkItemListFilter{HasAttachments: &hasTrue})
	if err != nil || len(withAttachments) != 1 || len(withAttachments[0].Attachments) != 3 {
		t.Fatalf("work items has_attachments=true = %+v err=%v", withAttachments, err)
	}
	withoutAttachments, err := fx.service.ListWorkItems(ctx, bob, repo.ID, service.WorkItemListFilter{HasAttachments: &hasFalse})
	if err != nil || len(withoutAttachments) != 0 {
		t.Fatalf("work items has_attachments=false = %+v err=%v", withoutAttachments, err)
	}
	byPath, err := fx.service.ListWorkItems(ctx, bob, repo.ID, service.WorkItemListFilter{AttachmentPath: "z/last.md"})
	if err != nil || len(byPath) != 1 || byPath[0].Number != 1 {
		t.Fatalf("work items attachment_path filter = %+v err=%v", byPath, err)
	}
	byType, err := fx.service.ListWorkItems(ctx, bob, repo.ID, service.WorkItemListFilter{AttachmentContentType: "text/markdown"})
	if err != nil || len(byType) != 1 {
		t.Fatalf("work items attachment_content_type filter = %+v err=%v", byType, err)
	}

	// Download target returns a presigned GET URL that serves exact content.
	downloadTarget, err := fx.service.CreateWorkItemAttachmentDownloadTarget(ctx, bob, repo.ID, 1, attachmentA.ID)
	if err != nil || downloadTarget.AttachmentID != attachmentA.ID || downloadTarget.Path != "docs/spec.txt" ||
		downloadTarget.ContentType != "text/plain" || downloadTarget.SHA256 != digestA ||
		downloadTarget.SizeBytes != int64(len(contentA)) || downloadTarget.DownloadURL == "" || downloadTarget.ExpiresAt == "" {
		t.Fatalf("download target = %+v err=%v", downloadTarget, err)
	}
	downloadURL, _ := url.Parse(downloadTarget.DownloadURL)
	reader, info, err := fx.service.OpenObject(ctx, digestA, downloadURL.Query().Get("expires"), downloadURL.Query().Get("signature"))
	if err != nil || info.SizeBytes != int64(len(contentA)) {
		t.Fatalf("OpenObject attachment = %+v err=%v", info, err)
	}
	downloaded, _ := io.ReadAll(reader)
	reader.Close()
	if !bytes.Equal(downloaded, contentA) {
		t.Fatalf("downloaded attachment = %q", downloaded)
	}

	// Immutable metadata: duplicate path conflicts; replacing requires delete + new upload.
	if _, err := fx.service.CreateWorkItemAttachment(ctx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "docs/spec.txt", ContentType: "text/plain", SHA256: digestA, SizeBytes: int64(len(contentA)),
	}, apiMeta()); model.Code(err) != "attachment_exists" {
		t.Fatalf("duplicate path code = %q", model.Code(err))
	}
	// RBAC: read-only product-team can read/list/download target, not mutate; outsider forbidden.
	readOnlyTarget, err := fx.service.CreateWorkItemAttachmentDownloadTarget(ctx, bob, repo.ID, 1, attachmentA.ID)
	if err != nil || readOnlyTarget.DownloadURL == "" {
		t.Fatalf("bob download target = %+v err=%v", readOnlyTarget, err)
	}
	if _, err := fx.service.CreateWorkItemAttachmentUploadTarget(ctx, bob, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "x.txt", ContentType: "text/plain", SHA256: digestA, SizeBytes: int64(len(contentA)),
	}); model.Code(err) != "forbidden" {
		t.Fatalf("bob upload target code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateWorkItemAttachment(ctx, bob, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "x.txt", ContentType: "text/plain", SHA256: digestA, SizeBytes: int64(len(contentA)),
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob add attachment code = %q", model.Code(err))
	}
	if _, err := fx.service.DeleteWorkItemAttachment(ctx, bob, repo.ID, 1, attachmentA.ID, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob delete attachment code = %q", model.Code(err))
	}
	if _, err := fx.service.ListWorkItemAttachments(ctx, dave, repo.ID, 1, service.WorkItemAttachmentListFilter{}); model.Code(err) != "forbidden" {
		t.Fatalf("dave list attachments code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateWorkItemAttachmentDownloadTarget(ctx, dave, repo.ID, 1, attachmentA.ID); model.Code(err) != "forbidden" {
		t.Fatalf("dave download target code = %q", model.Code(err))
	}
	if _, err := fx.service.GetWorkItem(ctx, dave, repo.ID, 1); model.Code(err) != "forbidden" {
		t.Fatalf("dave work item code = %q", model.Code(err))
	}

	// GC keeps referenced attachment objects and deletes orphaned objects after delete metadata.
	if _, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{Now: time.Now().UTC().Add(time.Minute), OrphanGrace: 0}); err != nil {
		t.Fatalf("recovery before delete: %v", err)
	}
	if _, err := fx.objects.Stat(ctx, digestB); err != nil {
		t.Fatalf("referenced attachment object GC'd: %v", err)
	}
	deleted, err := fx.service.DeleteWorkItemAttachment(ctx, alice, repo.ID, 1, attachmentB.ID, apiMeta())
	if err != nil || deleted.ID != attachmentB.ID || deleted.Path != "z/last.md" {
		t.Fatalf("DeleteWorkItemAttachment = %+v err=%v", deleted, err)
	}
	if _, err := fx.objects.Stat(ctx, digestB); err != nil {
		t.Fatalf("object deleted before orphan GC: %v", err)
	}
	if _, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{Now: time.Now().UTC().Add(time.Minute), OrphanGrace: 0}); err != nil {
		t.Fatalf("recovery after delete: %v", err)
	}
	if _, err := fx.objects.Stat(ctx, digestB); !errors.Is(err, objstore.ErrObjectNotFound) {
		t.Fatalf("orphan attachment object still present err=%v", err)
	}
	if _, err := fx.objects.Stat(ctx, digestA); err != nil {
		t.Fatalf("shared digest object deleted while other attachment references remain: %v", err)
	}
	usage, err = fx.service.GetProjectStorageQuota(ctx, owner, "work")
	if err != nil || usage.UsedBytes != int64(len(contentA)) {
		t.Fatalf("quota usage after delete = %+v err=%v", usage, err)
	}
	// Replacement via delete + new upload for same path is allowed; old metadata is immutable.
	if _, err := fx.service.DeleteWorkItemAttachment(ctx, alice, repo.ID, 1, attachmentCopy.ID, apiMeta()); err != nil {
		t.Fatalf("delete copy attachment: %v", err)
	}
	contentC := []byte("replacement content\n")
	digestC := attachmentDigest(contentC)
	uploadAttachmentViaTarget(t, fx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "a-notes.txt", ContentType: "text/plain", SHA256: digestC, SizeBytes: int64(len(contentC)),
	}, contentC)
	if _, err := fx.service.CreateWorkItemAttachment(ctx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "a-notes.txt", ContentType: "text/plain", SHA256: digestC, SizeBytes: int64(len(contentC)),
	}, apiMeta()); err != nil {
		t.Fatalf("re-add replacement path: %v", err)
	}
	// Remaining validation and not-found surfaces.
	for _, tc := range []struct {
		input service.AddWorkItemAttachmentInput
		code  string
	}{
		{service.AddWorkItemAttachmentInput{Path: "../escape.txt", ContentType: "text/plain", SHA256: digestA, SizeBytes: 1}, "invalid_attachment_path"},
		{service.AddWorkItemAttachmentInput{Path: strings.Repeat("a", model.MaxAttachmentPathLength+1), ContentType: "text/plain", SHA256: digestA, SizeBytes: 1}, "invalid_attachment_path"},
		{service.AddWorkItemAttachmentInput{Path: "bad.exe", ContentType: "text/plain", SHA256: digestA, SizeBytes: 1}, "invalid_attachment_path"},
		{service.AddWorkItemAttachmentInput{Path: "x.txt", ContentType: "text/html", SHA256: digestA, SizeBytes: 1}, "invalid_attachment_type"},
		{service.AddWorkItemAttachmentInput{Path: "x.txt", ContentType: "not a media type", SHA256: digestA, SizeBytes: 1}, "invalid_attachment_type"},
		{service.AddWorkItemAttachmentInput{Path: "x.txt", ContentType: "text/plain", SHA256: "bad", SizeBytes: 1}, "invalid_sha256"},
		{service.AddWorkItemAttachmentInput{Path: "x.txt", ContentType: "text/plain", SHA256: digestA, SizeBytes: 0}, "invalid_attachment_size"},
		{service.AddWorkItemAttachmentInput{Path: "x.txt", ContentType: "text/plain", SHA256: digestA, SizeBytes: model.MaxAttachmentSizeBytes + 1}, "attachment_too_large"},
	} {
		if _, err := fx.service.CreateWorkItemAttachmentUploadTarget(ctx, alice, repo.ID, 1, tc.input); model.Code(err) != tc.code {
			t.Fatalf("validation input %+v code = %q want %q (err=%v)", tc.input, model.Code(err), tc.code, err)
		}
	}
	if _, err := fx.service.CreateWorkItemAttachment(ctx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "missing.txt", ContentType: "text/plain", SHA256: attachmentDigest([]byte("missing content")), SizeBytes: int64(len("missing content")),
	}, apiMeta()); model.Code(err) != "attachment_object_missing" {
		t.Fatalf("missing object code = %q", model.Code(err))
	}
	if _, err := fx.service.GetWorkItemAttachment(ctx, alice, repo.ID, 1, 9999); model.Code(err) != "attachment_not_found" {
		t.Fatalf("missing attachment code = %q", model.Code(err))
	}
	if _, err := fx.service.ListWorkItemAttachments(ctx, alice, repo.ID, 1, service.WorkItemAttachmentListFilter{Path: "../bad"}); model.Code(err) != "invalid_request" {
		t.Fatalf("bad attachment filter code = %q", model.Code(err))
	}
}

func TestWorkItemAttachmentQuotaRejectionAndAudit(t *testing.T) {
	fx, owner, alice, _, _, repo := workItemFixture(t)
	ctx := context.Background()
	if _, err := fx.service.CreateIssue(ctx, alice, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Quota issue"}, apiMeta()); err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	content := []byte("quota attachment content\n")
	digest := attachmentDigest(content)
	quota := int64(len(content))
	if _, err := fx.service.UpdateProjectStorageQuota(ctx, owner, "work", &quota, apiMeta()); err != nil {
		t.Fatalf("UpdateProjectStorageQuota: %v", err)
	}
	uploadAttachmentViaTarget(t, fx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "quota.txt", ContentType: "text/plain", SHA256: digest, SizeBytes: int64(len(content)),
	}, content)
	if _, err := fx.service.CreateWorkItemAttachment(ctx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "quota.txt", ContentType: "text/plain", SHA256: digest, SizeBytes: int64(len(content)),
	}, apiMeta()); err != nil {
		t.Fatalf("CreateWorkItemAttachment within quota: %v", err)
	}
	extra := []byte("over-quota attachment\n")
	extraDigest := attachmentDigest(extra)
	_, err := fx.service.CreateWorkItemAttachmentUploadTarget(ctx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "extra.txt", ContentType: "text/plain", SHA256: extraDigest, SizeBytes: int64(len(extra)),
	})
	if model.Code(err) != "quota_exceeded" {
		t.Fatalf("over quota upload target code = %q err=%v", model.Code(err), err)
	}
	// Project quota rejection audit is recorded for attachments.
	var rejected int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'project.quota_rejected'`).Scan(&rejected); err != nil || rejected != 1 {
		t.Fatalf("quota rejection audit count = %d err=%v", rejected, err)
	}
	var added int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'issue.attachment_added'`).Scan(&added); err != nil || added != 1 {
		t.Fatalf("attachment added audit count = %d err=%v", added, err)
	}
}
