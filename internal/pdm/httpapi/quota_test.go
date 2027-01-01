package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
)

func TestStorageQuotaHTTPValidateReserveAndRBAC(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	owner, err := env.st.CreateUserWithRole(ctx, "owner", "owner@example.test", model.RoleManager)
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["owner-token"] = owner
	tokens["dave-token"] = dave

	// Create project with initial quota as admin for the manager owner.
	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "work", "name": "Work", "owner_id": owner.ID, "storage_quota_bytes": 10,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	project := decodeProject(t, rec)
	if project.StorageQuotaBytes == nil || *project.StorageQuotaBytes != 10 {
		t.Fatalf("project quota = %+v", project.StorageQuotaBytes)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/storage-quota", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get storage quota status=%d body=%s", rec.Code, rec.Body.String())
	}
	var usage model.ProjectStorageUsage
	if err := json.Unmarshal(rec.Body.Bytes(), &usage); err != nil || usage.StorageQuotaBytes == nil || *usage.StorageQuotaBytes != 10 ||
		usage.UsedBytes != 0 || usage.ReservedBytes != 0 || usage.RemainingBytes == nil || *usage.RemainingBytes != 10 {
		t.Fatalf("initial usage = %+v err=%v", usage, err)
	}
	// Outsider cannot read or update project quota.
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/storage-quota", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave quota read status=%d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/storage-quota", "dave-token", map[string]any{"storage_quota_bytes": 100}); rec.Code != http.StatusForbidden {
		t.Fatalf("dave quota update status=%d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/storage-quota", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized quota read status=%d", rec.Code)
	}

	// Create repository and reserve/upload objects over HTTP.
	rec = env.request(t, http.MethodPost, "/api/v1/projects/work/repos", "owner-token", map[string]any{"slug": "part-x"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	repo := decodeRepository(t, rec)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repo.ID, 10)
	contentA := []byte("sixby!")
	contentB := []byte("five!")
	rec = env.request(t, http.MethodPost, repoPath+"/objects", "owner-token", map[string]any{
		"sha256": shaHexHTTP(contentA), "size_bytes": len(contentA),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload target A status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/objects", "owner-token", map[string]any{
		"sha256": shaHexHTTP(contentB), "size_bytes": len(contentB),
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "quota_exceeded" {
		t.Fatalf("over-quota upload target status=%d body=%s", rec.Code, rec.Body.String())
	}
	var quotaEnvelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &quotaEnvelope); err != nil ||
		quotaEnvelope.Error.Details["limit_bytes"] != float64(10) ||
		quotaEnvelope.Error.Details["reserved_bytes"] != float64(6) ||
		quotaEnvelope.Error.Details["requested_bytes"] != float64(5) {
		t.Fatalf("quota error details = %+v err=%v", quotaEnvelope.Error.Details, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/storage-quota", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("usage after reservation status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &usage); err != nil || usage.ReservedBytes != 6 || usage.RemainingBytes == nil || *usage.RemainingBytes != 4 {
		t.Fatalf("usage after reservation = %+v err=%v", usage, err)
	}

	// Project owners cannot change their project's quota; only admins can.
	if rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/storage-quota", "owner-token", map[string]any{"storage_quota_bytes": 100}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("owner quota update status=%d body=%s", rec.Code, rec.Body.String())
	}
	// PATCH quota validation and update/unlimited semantics (admin only).
	if rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/storage-quota", env.token, map[string]any{"storage_quota_bytes": -1}); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative quota status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/storage-quota", env.token, map[string]any{"storage_quota_bytes": "x"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid type quota status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/storage-quota", env.token, map[string]any{"other": 1}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown quota key status=%d", rec.Code)
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/storage-quota", env.token, map[string]any{"storage_quota_bytes": 0})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch zero quota status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &usage); err != nil || usage.StorageQuotaBytes == nil || *usage.StorageQuotaBytes != 0 {
		t.Fatalf("zero quota response = %+v err=%v", usage, err)
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/storage-quota", env.token, map[string]any{"storage_quota_bytes": nil})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch unlimited quota status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &usage); err != nil || usage.StorageQuotaBytes != nil || usage.RemainingBytes != nil {
		t.Fatalf("unlimited quota response = %+v err=%v", usage, err)
	}
	var updateAudits, rejectAudits int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'project.quota_updated' AND scope_id = ?`, project.ID).Scan(&updateAudits); err != nil || updateAudits != 2 {
		t.Fatalf("quota update audit count = %d err=%v, want 2", updateAudits, err)
	}
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'project.quota_rejected' AND scope_id = ?`, project.ID).Scan(&rejectAudits); err != nil || rejectAudits != 1 {
		t.Fatalf("quota rejected audit count = %d err=%v, want 1", rejectAudits, err)
	}
}
