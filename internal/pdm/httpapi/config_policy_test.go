package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
)

func templateSnapshot(t *testing.T) map[string]string {
	t.Helper()
	files, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	snapshot := make(map[string]string, len(files))
	for path, data := range files {
		snapshot[path] = string(data)
	}
	return snapshot
}

func decodePolicyValidation(t *testing.T, body []byte) policypkg.ValidationResult {
	t.Helper()
	var result policypkg.ValidationResult
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decode validation result: %v (body=%s)", err, string(body))
	}
	return result
}

func TestPolicyValidateEndpointAcceptsSnapshotAndCurrentHead(t *testing.T) {
	env := newTestEnv(t)
	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "customer-a", "name": "Customer A",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	project := decodeProject(t, rec)
	if project.ConfigRepoID <= 0 || project.DegradedPolicy {
		t.Fatalf("unexpected project bootstrap fields: %+v", project)
	}

	// Config repository is exposed as a normal repository resource.
	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-a/repos/.parametron", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get config repo status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	configRepo := decodeRepository(t, rec)
	if !configRepo.IsConfigRepo || configRepo.ID != project.ConfigRepoID || configRepo.Slug != model.ConfigRepoSlug {
		t.Fatalf("unexpected config repo: %+v", configRepo)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-a/repos", env.token, map[string]any{
		"slug": model.ConfigRepoSlug,
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_slug" {
		t.Fatalf("reserved config slug status=%d code=%q", rec.Code, decodeErrorCode(t, rec))
	}

	// Empty body validates the current config repository head.
	rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-a/policy/validate", env.token, map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("validate current head status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	result := decodePolicyValidation(t, rec.Body.Bytes())
	if !result.Valid || len(result.Diagnostics) != 0 {
		t.Fatalf("current head validation = %+v", result)
	}

	// Snapshot validation reports diagnostics without persisting.
	invalid := templateSnapshot(t)
	invalid["rbac/roles.yaml"] = strings.Replace(invalid["rbac/roles.yaml"], "  - policy:admin\n", "", 1) +
		"bogus_field: true\n"
	rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-a/policy/validate", env.token, map[string]any{
		"files": invalid,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("validate invalid snapshot status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	result = decodePolicyValidation(t, rec.Body.Bytes())
	if result.Valid || len(result.Diagnostics) == 0 {
		t.Fatalf("expected invalid diagnostics: %+v", result)
	}
	foundUnknown := false
	for _, diag := range result.Diagnostics {
		if diag.Code == "unknown_field" && diag.File == "rbac/roles.yaml" && diag.Path == "bogus_field" {
			foundUnknown = true
		}
	}
	if !foundUnknown {
		t.Fatalf("missing unknown_field diagnostic: %+v", result.Diagnostics)
	}

	var compiledCount int
	if err := env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM compiled_policies`).Scan(&compiledCount); err != nil {
		t.Fatalf("count compiled policies: %v", err)
	}
	if compiledCount != 1 {
		t.Fatalf("compiled policy rows = %d, want 1", compiledCount)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-a", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get project status = %d", rec.Code)
	}
	loaded := decodeProject(t, rec)
	if loaded.DegradedPolicy || loaded.ConfigRepoID != project.ConfigRepoID {
		t.Fatalf("snapshot validation must not alter project: %+v", loaded)
	}

	// Auth and missing project are enforced.
	rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-a/policy/validate", "", map[string]any{})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated validate status = %d, want 401", rec.Code)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/missing/policy/validate", env.token, map[string]any{})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing project validate status = %d, want 404", rec.Code)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-a/policy/validate", env.token, map[string]any{
		"files": map[string]string{},
		"bogus": true,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown request field status = %d, want 400", rec.Code)
	}
}
