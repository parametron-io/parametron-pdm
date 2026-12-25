package policy

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func defaultFiles(t *testing.T) map[string][]byte {
	t.Helper()
	files, err := DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	return files
}

func cloneFiles(files map[string][]byte) map[string][]byte {
	copied := make(map[string][]byte, len(files))
	for path, data := range files {
		copied[path] = append([]byte(nil), data...)
	}
	return copied
}

func TestDefaultTemplateValidatesAndCompilesDeterministically(t *testing.T) {
	files := defaultFiles(t)
	for _, required := range RequiredFiles {
		if _, ok := files[required]; !ok {
			t.Fatalf("default template missing required file %s", required)
		}
	}
	first, result := Compile(files)
	if !result.Valid {
		t.Fatalf("default template invalid: %+v", result.Diagnostics)
	}
	if len(result.Diagnostics) != 0 {
		t.Fatalf("diagnostics = %v, want empty", result.Diagnostics)
	}
	firstJSON, err := MarshalCompiled(first)
	if err != nil {
		t.Fatalf("MarshalCompiled: %v", err)
	}
	second, result := Compile(cloneFiles(files))
	if !result.Valid {
		t.Fatalf("second compile invalid: %+v", result.Diagnostics)
	}
	secondJSON, err := MarshalCompiled(second)
	if err != nil {
		t.Fatalf("MarshalCompiled(second): %v", err)
	}
	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("compiled policy is not deterministic")
	}
	if first.SchemaVersion != CompiledSchemaVersion || len(first.RBAC.Teams) != 3 || len(first.RBAC.Permissions) == 0 ||
		first.Notifications.DebounceSeconds != 45 || first.LockPolicy.LeaseHours == nil ||
		*first.LockPolicy.LeaseHours != 24 || len(first.Templates.Issue) == 0 || first.Templates.PR == "" {
		t.Fatalf("unexpected compiled policy: %+v", first)
	}
	narrowing := first.Workflows.RepoLifecycleNarrowing
	if len(narrowing.ReadOnlyStates) != 1 || narrowing.ReadOnlyStates[0] != "done" {
		t.Fatalf("read-only states = %v, want [done]", narrowing.ReadOnlyStates)
	}
	hidden := narrowing.HiddenTeamsByState["in-revision"]
	if len(hidden) != 1 || hidden[0] != "product-team" {
		t.Fatalf("hidden teams for in-revision = %v, want [product-team]", hidden)
	}
	var decoded CompiledPolicy
	if err := json.Unmarshal(firstJSON, &decoded); err != nil {
		t.Fatalf("decode compiled JSON: %v", err)
	}
	if decoded.Metadata.Repo.Fields[0].Key != "status" {
		t.Fatalf("unexpected compiled repo fields: %+v", decoded.Metadata.Repo.Fields)
	}
}

func TestValidationRejectsMissingFileAndUnknownFieldWithPaths(t *testing.T) {
	files := defaultFiles(t)
	delete(files, "policies/lock.yaml")
	files["rbac/teams.yaml"] = append(files["rbac/teams.yaml"], []byte("\nunknown_top: true\n")...)
	result := Validate(files)
	if result.Valid {
		t.Fatal("expected invalid result")
	}
	if !hasDiagnostic(result, "missing_file", "policies/lock.yaml", "") {
		t.Fatalf("missing missing_file diagnostic: %+v", result.Diagnostics)
	}
	if !hasDiagnostic(result, "unknown_field", "rbac/teams.yaml", "unknown_top") {
		t.Fatalf("missing unknown_field diagnostic with path: %+v", result.Diagnostics)
	}
}

func TestValidationReportsSemanticAndCrossReferenceDiagnostics(t *testing.T) {
	files := defaultFiles(t)
	teams := string(files["rbac/teams.yaml"])
	teams = strings.Replace(teams, "slug: mechanical", "slug: Mechanical Team", 1)
	teams = strings.Replace(teams, "role: mechanical", "role: missing_role", 1)
	files["rbac/teams.yaml"] = []byte(teams)

	roles := string(files["rbac/roles.yaml"])
	roles = strings.Replace(roles, "  - repo:read\n", "  - repo:read\n  - repo:read\n", 1)
	files["rbac/roles.yaml"] = []byte(roles)

	lock := string(files["policies/lock.yaml"])
	lock = strings.Replace(lock, "lease_hours: 24", "lease_hours: 0", 1)
	lock = strings.Replace(lock, "permission: locks:force_unlock", "permission: locks:unknown", 1)
	files["policies/lock.yaml"] = []byte(lock)

	metadata := string(files["metadata/issues-pr.yaml"])
	metadata = strings.Replace(metadata, "    default: backlog", "    default: unknown-status", 1)
	files["metadata/issues-pr.yaml"] = []byte(metadata)

	workflow := string(files["workflows/repo-lifecycle.yaml"])
	workflow = strings.Replace(workflow, "      - locks_empty", "      - unknown_guard", 1)
	files["workflows/repo-lifecycle.yaml"] = []byte(workflow)

	result := Validate(files)
	if result.Valid {
		t.Fatal("expected invalid result")
	}
	checks := []struct{ code, file, path string }{
		{"invalid_pattern", "rbac/teams.yaml", "teams[0].slug"},
		{"unknown_reference", "rbac/teams.yaml", "teams[0].role"},
		{"duplicate_value", "rbac/roles.yaml", "permissions[1]"},
		{"invalid_value", "metadata/issues-pr.yaml", "fields[0].default"},
		{"invalid_value", "workflows/repo-lifecycle.yaml", "rules[0].guards[0]"},
		{"invalid_value", "policies/lock.yaml", "lease_hours"},
		{"unknown_reference", "policies/lock.yaml", "force_unlock.permission"},
	}
	for _, check := range checks {
		if !hasDiagnostic(result, check.code, check.file, check.path) {
			t.Fatalf("missing diagnostic %+v in %+v", check, result.Diagnostics)
		}
	}
	for i := 1; i < len(result.Diagnostics); i++ {
		if result.Diagnostics[i-1] == result.Diagnostics[i] {
			t.Fatalf("duplicate diagnostics not deduplicated: %+v", result.Diagnostics)
		}
	}
}

func TestValidationRejectsInvalidYAMLAndDuplicateKeys(t *testing.T) {
	files := defaultFiles(t)
	files["templates/ci.yaml"] = []byte("apiVersion: parametron.pdm/v1\nkind: JobTemplate\njobs: [\n")
	result := Validate(files)
	if !hasDiagnostic(result, "invalid_yaml", "templates/ci.yaml", "") {
		t.Fatalf("missing invalid_yaml diagnostic: %+v", result.Diagnostics)
	}

	files = defaultFiles(t)
	dup := append(files["rbac/teams.yaml"], []byte("\nkind: TeamCatalog\n")...)
	files["rbac/teams.yaml"] = dup
	result = Validate(files)
	if !hasDiagnostic(result, "duplicate_key", "rbac/teams.yaml", "kind") {
		t.Fatalf("missing duplicate_key diagnostic: %+v", result.Diagnostics)
	}
}

func TestValidationRejectsInvalidTemplatesAndMarkdown(t *testing.T) {
	files := defaultFiles(t)
	files["templates/ci.yaml"] = []byte("apiVersion: parametron.pdm/v1\nkind: JobTemplate\njobs:\n  - name: bad name\n    workflow: shell\n")
	files["templates/pr.md"] = []byte("  \n")
	files["templates/issue/BadName.md"] = []byte("x")
	result := Validate(files)
	if hasDiagnostic(result, "missing_file", "templates/issue/default.md", "") {
		// default template still exists; this assertion documents expected presence
		t.Fatalf("unexpected missing default template: %+v", result.Diagnostics)
	}
	for _, check := range []struct{ code, file, path string }{
		{"invalid_pattern", "templates/ci.yaml", "jobs[0].name"},
		{"invalid_value", "templates/ci.yaml", "jobs[0].workflow"},
		{"invalid_value", "templates/pr.md", ""},
		{"invalid_pattern", "templates/issue/BadName.md", ""},
	} {
		if !hasDiagnostic(result, check.code, check.file, check.path) {
			t.Fatalf("missing diagnostic %+v in %+v", check, result.Diagnostics)
		}
	}
}

func TestValidationRejectsInvalidWorkflowNarrowingActions(t *testing.T) {
	files := defaultFiles(t)
	workflow := string(files["workflows/repo-lifecycle.yaml"])
	workflow = strings.Replace(workflow,
		"    guards:\n      - locks_empty\n    actions:\n      - type: set-repo-metadata\n        field: status\n        value: in-progress",
		"    guards:\n      - locks_empty\n    actions:\n      - type: set-repo-readonly", 1)
	files["workflows/repo-lifecycle.yaml"] = []byte(workflow)
	result := Validate(files)
	if !hasDiagnostic(result, "invalid_value", "workflows/repo-lifecycle.yaml", "rules[0].actions") {
		t.Fatalf("missing set-repo-readonly status diagnostic: %+v", result.Diagnostics)
	}
	if hasDiagnostic(result, "invalid_value", "workflows/repo-lifecycle.yaml", "rules[0].actions[0].type") {
		t.Fatalf("unexpected invalid action type diagnostic: %+v", result.Diagnostics)
	}

	files = defaultFiles(t)
	issues := string(files["workflows/issues-pr.yaml"])
	issues += "\n  - name: bad-readonly\n    event: pr.opened\n    actions:\n      - type: set-repo-readonly\n"
	files["workflows/issues-pr.yaml"] = []byte(issues)
	result = Validate(files)
	if !hasDiagnostic(result, "invalid_value", "workflows/issues-pr.yaml", "rules[3].actions[0].type") {
		t.Fatalf("missing scope diagnostic for set-repo-readonly: %+v", result.Diagnostics)
	}
}

func TestCompileRejectsInvalidPolicyWithEmptyBlob(t *testing.T) {
	files := defaultFiles(t)
	delete(files, "rbac/roles.yaml")
	compiled, result := Compile(files)
	if result.Valid {
		t.Fatal("expected invalid compile")
	}
	if len(result.Diagnostics) == 0 || compiled.SchemaVersion != "" || len(compiled.RBAC.Teams) != 0 {
		t.Fatalf("invalid compile must not produce a compiled policy: policy=%+v result=%+v", compiled, result)
	}
}

func hasDiagnostic(result ValidationResult, code, file, path string) bool {
	for _, diag := range result.Diagnostics {
		if diag.Code == code && diag.File == file && diag.Path == path {
			return true
		}
	}
	return false
}
