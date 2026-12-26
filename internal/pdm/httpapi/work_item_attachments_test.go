package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
)

func attachmentSHAHTTP(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func TestWorkItemAttachmentAPIFlowLimitsRBACAndPresignedTransfer(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	alice, err := env.st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := env.st.CreateUser(ctx, "bob", "bob@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["alice"] = alice
	tokens["bob"] = bob
	tokens["dave"] = dave
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/mechanical/members", env.token, map[string]any{
		"user_ids": []int64{alice.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign alice: %d %s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/product-team/members", env.token, map[string]any{
		"user_ids": []int64{bob.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign bob: %d %s", rec.Code, rec.Body.String())
	}
	rec := env.request(t, http.MethodPost, repoPath+"/work-items", "alice", map[string]any{
		"issue_type": "defect", "title": "Attachment issue",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create issue status=%d body=%s", rec.Code, rec.Body.String())
	}
	var issue model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &issue); err != nil || issue.Number != 1 {
		t.Fatalf("decode issue = %+v err=%v", issue, err)
	}
	attachmentsPath := repoPath + "/work-items/1/attachments"
	content := []byte("http attachment content\n")
	digest := attachmentSHAHTTP(content)
	createBody := map[string]any{
		"path": "docs/spec.txt", "content_type": "text/plain; charset=utf-8",
		"sha256": digest, "size_bytes": len(content),
	}

	// Upload target + presigned PUT (no bearer token), then add immutable metadata.
	rec = env.request(t, http.MethodPost, attachmentsPath+"/upload-target", "alice", createBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("attachment upload target status=%d body=%s", rec.Code, rec.Body.String())
	}
	var target uploadTargetHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &target); err != nil || target.SHA256 != digest || target.SizeBytes != int64(len(content)) || target.AlreadyPresent {
		t.Fatalf("attachment upload target = %+v err=%v", target, err)
	}
	uploadURL, err := url.Parse(target.UploadURL)
	if err != nil {
		t.Fatalf("parse upload url: %v", err)
	}
	if put := rawRequest(env, http.MethodPut, uploadURL.RequestURI(), content); put.Code != http.StatusOK {
		t.Fatalf("presigned attachment PUT status=%d body=%s", put.Code, put.Body.String())
	}
	// Add before upload fails for a missing object.
	missingContent := []byte("never uploaded\n")
	missingDigest := attachmentSHAHTTP(missingContent)
	rec = env.request(t, http.MethodPost, attachmentsPath, "alice", map[string]any{
		"path": "missing.txt", "content_type": "text/plain", "sha256": missingDigest, "size_bytes": len(missingContent),
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "attachment_object_missing" {
		t.Fatalf("missing object add status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, attachmentsPath, "alice", createBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create attachment status=%d body=%s", rec.Code, rec.Body.String())
	}
	var attachment model.WorkItemAttachment
	if err := json.Unmarshal(rec.Body.Bytes(), &attachment); err != nil {
		t.Fatalf("decode attachment: %v", err)
	}
	if attachment.ID == 0 || attachment.Path != "docs/spec.txt" || attachment.ContentType != "text/plain" ||
		attachment.SizeBytes != int64(len(content)) || attachment.SHA256 != digest || attachment.UploadedBy != alice.ID ||
		attachment.DownloadURL == "" || attachment.DownloadExpiresAt == "" ||
		rec.Header().Get("Location") != attachmentsPath+"/"+strconv.FormatInt(attachment.ID, 10) {
		t.Fatalf("unexpected attachment=%+v Location=%q", attachment, rec.Header().Get("Location"))
	}
	if rec = env.request(t, http.MethodPost, attachmentsPath, "alice", createBody); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "attachment_exists" {
		t.Fatalf("duplicate attachment status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Upload alias reports already-present object and adds a second path for ordering.
	aliasRec := env.request(t, http.MethodPost, attachmentsPath+"/upload", "alice", map[string]any{
		"path": "a-first.txt", "content_type": "text/plain", "sha256": digest, "size_bytes": len(content),
	})
	if aliasRec.Code != http.StatusOK {
		t.Fatalf("upload alias status=%d body=%s", aliasRec.Code, aliasRec.Body.String())
	}
	var aliasTarget uploadTargetHTTP
	_ = json.Unmarshal(aliasRec.Body.Bytes(), &aliasTarget)
	if !aliasTarget.AlreadyPresent {
		t.Fatalf("upload alias expected already_present: %+v", aliasTarget)
	}
	rec = env.request(t, http.MethodPost, attachmentsPath, "alice", map[string]any{
		"path": "a-first.txt", "content_type": "text/plain", "sha256": digest, "size_bytes": len(content),
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create second path status=%d body=%s", rec.Code, rec.Body.String())
	}
	var secondAttachment model.WorkItemAttachment
	_ = json.Unmarshal(rec.Body.Bytes(), &secondAttachment)

	// List/filter/order for read-only team member and WorkItem response exposure.
	rec = env.request(t, http.MethodGet, attachmentsPath, "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list attachments status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		WorkItemID  int64                      `json:"work_item_id"`
		Number      int                        `json:"number"`
		Attachments []model.WorkItemAttachment `json:"attachments"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || list.WorkItemID != issue.ID || list.Number != 1 ||
		len(list.Attachments) != 2 || list.Attachments[0].Path != "a-first.txt" || list.Attachments[1].Path != "docs/spec.txt" {
		t.Fatalf("attachment list = %+v err=%v", list, err)
	}
	rec = env.request(t, http.MethodGet, attachmentsPath+"?path=docs/spec.txt&content_type=text/plain&sha256="+digest, "bob", nil)
	var filtered struct {
		Attachments []model.WorkItemAttachment `json:"attachments"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &filtered)
	if rec.Code != http.StatusOK || len(filtered.Attachments) != 1 || filtered.Attachments[0].ID != attachment.ID {
		t.Fatalf("filtered attachment list = %+v status=%d body=%s", filtered, rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, attachmentsPath+"?bogus=1", "bob", nil)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("unknown attachment query status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, attachmentsPath+"?path=../bad", "bob", nil)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("invalid attachment filter status=%d body=%s", rec.Code, rec.Body.String())
	}
	// WorkItem responses include metadata and work-item list attachment filters.
	rec = env.request(t, http.MethodGet, repoPath+"/work-items/1", "bob", nil)
	var workItem model.WorkItem
	_ = json.Unmarshal(rec.Body.Bytes(), &workItem)
	if rec.Code != http.StatusOK || len(workItem.Attachments) != 2 || workItem.Attachments[0].Path != "a-first.txt" {
		t.Fatalf("work item attachments = %+v status=%d", workItem.Attachments, rec.Code)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/work-items?has_attachments=true", "bob", nil)
	var workItems struct {
		WorkItems []model.WorkItem `json:"work_items"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &workItems)
	if rec.Code != http.StatusOK || len(workItems.WorkItems) != 1 || workItems.WorkItems[0].Number != 1 {
		t.Fatalf("work items has_attachments=true = %+v status=%d body=%s", workItems, rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/work-items?has_attachments=false", "bob", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &workItems)
	if rec.Code != http.StatusOK || len(workItems.WorkItems) != 0 {
		t.Fatalf("work items has_attachments=false = %+v", workItems)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/work-items?has_attachments=maybe", "bob", nil)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("invalid has_attachments status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/work-items?attachment_path=docs/spec.txt&attachment_content_type=text/plain", "bob", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &workItems)
	if rec.Code != http.StatusOK || len(workItems.WorkItems) != 1 {
		t.Fatalf("work item attachment filters = %+v status=%d", workItems, rec.Code)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/work-items?attachment_content_type=text/html", "bob", nil)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("invalid attachment_content_type filter status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Get attachment metadata and presigned download target/content.
	rec = env.request(t, http.MethodGet, attachmentsPath+"/"+strconv.FormatInt(attachment.ID, 10), "bob", nil)
	var fetched model.WorkItemAttachment
	_ = json.Unmarshal(rec.Body.Bytes(), &fetched)
	if rec.Code != http.StatusOK || fetched.ID != attachment.ID || fetched.DownloadURL == "" {
		t.Fatalf("get attachment = %+v status=%d body=%s", fetched, rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, attachmentsPath+"/"+strconv.FormatInt(attachment.ID, 10)+"/download", "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("download target status=%d body=%s", rec.Code, rec.Body.String())
	}
	var downloadTarget model.AttachmentDownloadTarget
	if err := json.Unmarshal(rec.Body.Bytes(), &downloadTarget); err != nil ||
		downloadTarget.AttachmentID != attachment.ID || downloadTarget.SHA256 != digest ||
		downloadTarget.SizeBytes != int64(len(content)) || downloadTarget.DownloadURL == "" || downloadTarget.ExpiresAt == "" ||
		downloadTarget.Path != "docs/spec.txt" || downloadTarget.ContentType != "text/plain" {
		t.Fatalf("download target = %+v err=%v", downloadTarget, err)
	}
	downloadURL, err := url.Parse(downloadTarget.DownloadURL)
	if err != nil {
		t.Fatalf("parse download url: %v", err)
	}
	downloadRec := rawRequest(env, http.MethodGet, downloadURL.RequestURI(), nil)
	if downloadRec.Code != http.StatusOK || !bytes.Equal(downloadRec.Body.Bytes(), content) {
		t.Fatalf("presigned attachment GET status=%d body=%q", downloadRec.Code, downloadRec.Body.String())
	}

	// RBAC: read-only team member can read/download target but not mutate; outsider/unauth denied.
	for _, tc := range []struct {
		method string
		path   string
		token  string
		body   map[string]any
		code   int
	}{
		{http.MethodPost, attachmentsPath + "/upload-target", "bob", createBody, http.StatusForbidden},
		{http.MethodPost, attachmentsPath, "bob", createBody, http.StatusForbidden},
		{http.MethodDelete, attachmentsPath + "/" + strconv.FormatInt(attachment.ID, 10), "bob", nil, http.StatusForbidden},
		{http.MethodGet, attachmentsPath, "dave", nil, http.StatusForbidden},
		{http.MethodGet, attachmentsPath + "/" + strconv.FormatInt(attachment.ID, 10), "dave", nil, http.StatusForbidden},
		{http.MethodGet, attachmentsPath + "/" + strconv.FormatInt(attachment.ID, 10) + "/download", "dave", nil, http.StatusForbidden},
		{http.MethodDelete, attachmentsPath + "/" + strconv.FormatInt(attachment.ID, 10), "dave", nil, http.StatusForbidden},
		{http.MethodGet, attachmentsPath, "", nil, http.StatusUnauthorized},
		{http.MethodPost, attachmentsPath, "", createBody, http.StatusUnauthorized},
	} {
		rec = env.request(t, tc.method, tc.path, tc.token, tc.body)
		if rec.Code != tc.code {
			t.Fatalf("RBAC %s %s token=%q status=%d want=%d body=%s", tc.method, tc.path, tc.token, rec.Code, tc.code, rec.Body.String())
		}
	}

	// Path/type/size/sha validation status mappings.
	for _, tc := range []struct {
		body map[string]any
		code int
		err  string
	}{
		{map[string]any{"path": "../escape.txt", "content_type": "text/plain", "sha256": digest, "size_bytes": len(content)}, http.StatusBadRequest, "invalid_attachment_path"},
		{map[string]any{"path": "bad.exe", "content_type": "text/plain", "sha256": digest, "size_bytes": len(content)}, http.StatusBadRequest, "invalid_attachment_path"},
		{map[string]any{"path": "x.txt", "content_type": "text/html", "sha256": digest, "size_bytes": len(content)}, http.StatusBadRequest, "invalid_attachment_type"},
		{map[string]any{"path": "x.txt", "content_type": "text/plain", "sha256": digest, "size_bytes": 0}, http.StatusBadRequest, "invalid_attachment_size"},
		{map[string]any{"path": "x.txt", "content_type": "text/plain", "sha256": digest, "size_bytes": model.MaxAttachmentSizeBytes + 1}, http.StatusRequestEntityTooLarge, "attachment_too_large"},
		{map[string]any{"path": "x.txt", "content_type": "text/plain", "sha256": "bad", "size_bytes": 1}, http.StatusBadRequest, "invalid_sha256"},
	} {
		rec = env.request(t, http.MethodPost, attachmentsPath+"/upload-target", "alice", tc.body)
		if rec.Code != tc.code || decodeErrorCode(t, rec) != tc.err {
			t.Fatalf("validation body %+v status=%d want=%d body=%s", tc.body, rec.Code, tc.code, rec.Body.String())
		}
	}
	// Not-found surfaces.
	rec = env.request(t, http.MethodGet, attachmentsPath+"/9999", "bob", nil)
	if rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "attachment_not_found" {
		t.Fatalf("missing attachment status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, attachmentsPath+"/not-a-number", "bob", nil)
	if rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "attachment_not_found" {
		t.Fatalf("invalid attachment id status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/work-items/99/attachments", "bob", nil)
	if rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "work_item_not_found" {
		t.Fatalf("missing work item attachments status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Delete metadata as writer; object remains immutable until GC and audit records both mutations.
	for _, id := range []int64{attachment.ID, secondAttachment.ID} {
		rec = env.request(t, http.MethodDelete, attachmentsPath+"/"+strconv.FormatInt(id, 10), "alice", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("delete attachment %d status=%d body=%s", id, rec.Code, rec.Body.String())
		}
		var deleted model.WorkItemAttachment
		_ = json.Unmarshal(rec.Body.Bytes(), &deleted)
		if deleted.ID != id {
			t.Fatalf("deleted attachment = %+v", deleted)
		}
		rec = env.request(t, http.MethodGet, attachmentsPath+"/"+strconv.FormatInt(id, 10), "bob", nil)
		if rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "attachment_not_found" {
			t.Fatalf("deleted attachment get status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	rec = env.request(t, http.MethodGet, attachmentsPath, "bob", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if rec.Code != http.StatusOK || len(list.Attachments) != 0 {
		t.Fatalf("attachments after delete = %+v", list)
	}
	if stat, err := env.objects.Stat(ctx, digest); err != nil || stat.SizeBytes != int64(len(content)) {
		t.Fatalf("immutable object removed immediately on metadata delete: %+v err=%v", stat, err)
	}
	for _, action := range []string{"issue.attachment_added", "issue.attachment_deleted"} {
		var count int
		if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(&count); err != nil || count == 0 {
			t.Fatalf("audit %s count=%d err=%v", action, count, err)
		}
	}
}
