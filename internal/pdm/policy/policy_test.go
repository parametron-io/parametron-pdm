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
		*first.LockPolicy.LeaseHours != 24 || len(first.Templates.Issue) == 0 || first.Templates.PR == "" ||
		first.Workflows.Approval == nil || first.Workflows.Approval.Team != "managers" ||
		first.Workflows.Approval.Needed == nil || *first.Workflows.Approval.Needed != 1 ||
		first.Workflows.Approval.AskAgain == nil || !*first.Workflows.Approval.AskAgain {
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
	if decoded.Workflows.Approval == nil || decoded.Workflows.Approval.Team != "managers" ||
		decoded.Workflows.Approval.Needed == nil || *decoded.Workflows.Approval.Needed != 1 ||
		decoded.Workflows.Approval.AskAgain == nil || !*decoded.Workflows.Approval.AskAgain {
		t.Fatalf("unexpected decoded approval policy: %+v", decoded.Workflows.Approval)
	}
}

func replaceApprovalBlock(t *testing.T, files map[string][]byte, block string) {
	t.Helper()
	workflow := string(files["workflows/repo-lifecycle.yaml"])
	const marker = "approval:\n  team: managers\n  needed: 1\n  ask_again: true\n"
	if !strings.Contains(workflow, marker) {
		t.Fatal("default repo-lifecycle template missing approval block")
	}
	files["workflows/repo-lifecycle.yaml"] = []byte(strings.Replace(workflow, marker, block, 1))
}

func TestDefaultWorkflowDoesNotRequireCIPassed(t *testing.T) {
	files := defaultFiles(t)
	compiled, result := Compile(files)
	if !result.Valid {
		t.Fatalf("default template invalid: %+v", result.Diagnostics)
	}
	for _, rule := range compiled.Workflows.RepoLifecycle {
		for _, guard := range rule.Guards {
			if guard == "ci_passed" {
				t.Fatalf("default rule %q must not include ci_passed guard", rule.Name)
			}
		}
	}

	workflow := string(files["workflows/repo-lifecycle.yaml"])
	const marker = "  - name: submit-for-review\n    event: manual.transition\n    when:\n      field: status\n      equals: in-progress\n    guards:\n      - locks_empty\n"
	if !strings.Contains(workflow, marker) {
		t.Fatal("default repo-lifecycle template missing submit-for-review guard block")
	}
	files["workflows/repo-lifecycle.yaml"] = []byte(strings.Replace(workflow, marker, marker+"      - ci_passed\n", 1))
	if result := Validate(files); !result.Valid {
		t.Fatalf("explicit ci_passed guard should remain valid: %+v", result.Diagnostics)
	}
}

func TestApprovalPolicyValidationAcceptsAndRejects(t *testing.T) {
	allowed := []struct {
		name     string
		block    string
		wantNil  bool
		team     string
		needed   int
		askAgain bool
	}{
		{"absent", "", true, "", 0, false},
		{"needed zero", "approval:\n  team: managers\n  needed: 0\n  ask_again: false\n", false, "managers", 0, false},
		{"needed one", "approval:\n  team: managers\n  needed: 1\n  ask_again: true\n", false, "managers", 1, true},
		{"needed two", "approval:\n  team: mechanical\n  needed: 2\n  ask_again: false\n", false, "mechanical", 2, false},
		{"needed three", "approval:\n  team: product-team\n  needed: 3\n  ask_again: true\n", false, "product-team", 3, true},
	}
	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			files := defaultFiles(t)
			replaceApprovalBlock(t, files, tc.block)
			compiled, result := Compile(files)
			if !result.Valid {
				t.Fatalf("expected valid compile, got diagnostics: %+v", result.Diagnostics)
			}
			if tc.wantNil {
				if compiled.Workflows.Approval != nil {
					t.Fatalf("expected nil approval, got %+v", compiled.Workflows.Approval)
				}
				return
			}
			approval := compiled.Workflows.Approval
			if approval == nil || approval.Team != tc.team || approval.Needed == nil || *approval.Needed != tc.needed ||
				approval.AskAgain == nil || *approval.AskAgain != tc.askAgain {
				t.Fatalf("unexpected compiled approval: %+v", approval)
			}
		})
	}

	rejected := []struct {
		name  string
		block string
		code  string
		path  string
	}{
		{"needed negative", "approval:\n  team: managers\n  needed: -1\n  ask_again: true\n", "invalid_value", "approval.needed"},
		{"needed too high", "approval:\n  team: managers\n  needed: 4\n  ask_again: true\n", "invalid_value", "approval.needed"},
		{"needed non-integer", "approval:\n  team: managers\n  needed: one\n  ask_again: true\n", "invalid_value", "approval.needed"},
		{"needed fractional positive", "approval:\n  team: managers\n  needed: 0.9\n  ask_again: true\n", "invalid_value", "approval.needed"},
		{"needed fractional negative", "approval:\n  team: managers\n  needed: -0.9\n  ask_again: true\n", "invalid_value", "approval.needed"},
		{"needed fractional mid", "approval:\n  team: managers\n  needed: 1.5\n  ask_again: true\n", "invalid_value", "approval.needed"},
		{"needed fractional high", "approval:\n  team: managers\n  needed: 3.9\n  ask_again: true\n", "invalid_value", "approval.needed"},
		{"empty approval", "approval:\n", "invalid_value", "approval"},
		{"missing team", "approval:\n  needed: 1\n  ask_again: true\n", "missing_required", "approval.team"},
		{"empty team", "approval:\n  team: \"  \"\n  needed: 1\n  ask_again: true\n", "missing_required", "approval.team"},
		{"unknown team", "approval:\n  team: missing\n  needed: 1\n  ask_again: true\n", "unknown_reference", "approval.team"},
		{"team with whitespace", "approval:\n  team: \" managers \"\n  needed: 1\n  ask_again: true\n", "unknown_reference", "approval.team"},
		{"missing needed", "approval:\n  team: managers\n  ask_again: true\n", "missing_required", "approval.needed"},
		{"missing ask_again", "approval:\n  team: managers\n  needed: 1\n", "missing_required", "approval.ask_again"},
		{"non-bool ask_again", "approval:\n  team: managers\n  needed: 1\n  ask_again: sometimes\n", "invalid_value", "approval.ask_again"},
		{"unknown field", "approval:\n  team: managers\n  needed: 1\n  ask_again: true\n  extra: true\n", "unknown_field", "approval.extra"},
		{"non-object approval", "approval: managers\n", "invalid_value", "approval"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			files := defaultFiles(t)
			replaceApprovalBlock(t, files, tc.block)
			result := Validate(files)
			if result.Valid {
				t.Fatalf("expected invalid result")
			}
			if !hasDiagnostic(result, tc.code, "workflows/repo-lifecycle.yaml", tc.path) {
				t.Fatalf("missing diagnostic %s at %s, got %+v", tc.code, tc.path, result.Diagnostics)
			}
		})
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

func TestRepoWorkflowEventValidationAcceptsPRMergedAndRejectsUnknown(t *testing.T) {
	files := defaultFiles(t)
	compiled, result := Compile(files)
	if !result.Valid {
		t.Fatalf("default template invalid: %+v", result.Diagnostics)
	}
	foundMergedRule := false
	for _, rule := range compiled.Workflows.RepoLifecycle {
		if rule.Name == "approve-release" {
			foundMergedRule = true
			if rule.Event != "pr.merged" {
				t.Fatalf("default approve-release event = %q, want pr.merged", rule.Event)
			}
		}
	}
	if !foundMergedRule {
		t.Fatal("default repo lifecycle missing approve-release rule")
	}
	for _, event := range []string{"pr.approved", "pr.merged", "manual.transition", "repo.first_checkin"} {
		files = defaultFiles(t)
		workflow := string(files["workflows/repo-lifecycle.yaml"])
		workflow = strings.Replace(workflow, "  - name: approve-release\n    event: pr.merged\n", "  - name: approve-release\n    event: "+event+"\n", 1)
		files["workflows/repo-lifecycle.yaml"] = []byte(workflow)
		if result := Validate(files); !result.Valid {
			t.Fatalf("repo workflow event %q should be valid: %+v", event, result.Diagnostics)
		}
	}
	files = defaultFiles(t)
	workflow := string(files["workflows/repo-lifecycle.yaml"])
	workflow = strings.Replace(workflow, "  - name: approve-release\n    event: pr.merged\n", "  - name: approve-release\n    event: pr.unknown\n", 1)
	files["workflows/repo-lifecycle.yaml"] = []byte(workflow)
	result = Validate(files)
	if result.Valid || !hasDiagnostic(result, "invalid_value", "workflows/repo-lifecycle.yaml", "rules[2].event") {
		t.Fatalf("unknown repo workflow event diagnostics = %+v", result.Diagnostics)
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
	files["templates/ci.yaml"] = []byte("apiVersion: parametron.pdm/v1\nkind: JobTemplate\njobs:\n  - name: bad name\n    workflow: unknown\n")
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

func TestValidationAcceptsGenericJobTemplates(t *testing.T) {
	files := defaultFiles(t)
	files["templates/ci.yaml"] = []byte(`apiVersion: parametron.pdm/v1
kind: JobTemplate
jobs:
  - name: default
    workflow: engine
    required_engine_version: ""
    required_adapters: [freecad]
  - name: shell-lint
    workflow: shell
    working_directory: src
    script: |
      echo lint
    environment:
      MODE: strict
    artifacts:
      - out/lint.txt
    required_capabilities: [shell-lint]
    timeout_seconds: 120
  - name: container-build
    workflow: container
    image: ghcr.io/example/build:1.0
    command: ["/bin/sh", "-c", "echo build"]
    artifacts: ["out/build.txt"]
    required_capabilities: [container-build]
`)
	result := Validate(files)
	if len(result.Diagnostics) != 0 {
		t.Fatalf("valid generic job templates produced diagnostics: %+v", result.Diagnostics)
	}
	compiled, compileResult := Compile(files)
	if !compileResult.Valid {
		t.Fatalf("compile failed: %+v", compileResult.Diagnostics)
	}
	if len(compiled.Templates.CI.Jobs) != 3 || compiled.Templates.CI.Jobs[1].Name != "shell-lint" ||
		compiled.Templates.CI.Jobs[2].Image != "ghcr.io/example/build:1.0" {
		t.Fatalf("compiled generic job templates = %+v", compiled.Templates.CI.Jobs)
	}
}

func TestValidationRejectsInvalidGenericJobTemplates(t *testing.T) {
	cases := []struct {
		name string
		job  string
		code string
		path string
	}{
		{"shell missing command/script", "  - name: shell-job\n    workflow: shell\n", "invalid_value", "jobs[0].command"},
		{"shell both command and script", "  - name: shell-job\n    workflow: shell\n    command: [echo]\n    script: echo\n", "invalid_value", "jobs[0].script"},
		{"shell working dir escape", "  - name: shell-job\n    workflow: shell\n    command: [echo]\n    working_directory: ../outside\n", "invalid_value", "jobs[0].working_directory"},
		{"shell reserved env", "  - name: shell-job\n    workflow: shell\n    command: [echo]\n    environment:\n      PDM_TOKEN: bad\n", "invalid_value", "jobs[0].environment.PDM_TOKEN"},
		{"shell invalid env key", "  - name: shell-job\n    workflow: shell\n    command: [echo]\n    environment:\n      BAD-KEY: bad\n", "invalid_pattern", "jobs[0].environment.BAD-KEY"},
		{"shell artifact escape", "  - name: shell-job\n    workflow: shell\n    command: [echo]\n    artifacts: [../secret]\n", "invalid_value", "jobs[0].artifacts[0]"},
		{"shell image invalid", "  - name: shell-job\n    workflow: shell\n    command: [echo]\n    image: alpine\n", "invalid_value", "jobs[0].image"},
		{"container missing image", "  - name: container-job\n    workflow: container\n    command: [echo]\n", "missing_required", "jobs[0].image"},
		{"executor mismatch", "  - name: shell-job\n    workflow: shell\n    executor: container\n    command: [echo]\n", "invalid_value", "jobs[0].executor"},
		{"unknown executor", "  - name: bad-job\n    workflow: lambda\n", "invalid_value", "jobs[0].workflow"},
		{"invalid timeout", "  - name: shell-job\n    workflow: shell\n    command: [echo]\n    timeout_seconds: 4000\n", "invalid_value", "jobs[0].timeout_seconds"},
		{"invalid capability", "  - name: shell-job\n    workflow: shell\n    command: [echo]\n    required_capabilities: [Bad Cap]\n", "invalid_pattern", "jobs[0].required_capabilities[0]"},
		{"engine with command", "  - name: default\n    workflow: engine\n    command: [echo]\n", "invalid_value", "jobs[0].command"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := defaultFiles(t)
			files["templates/ci.yaml"] = []byte("apiVersion: parametron.pdm/v1\nkind: JobTemplate\njobs:\n" + tc.job)
			result := Validate(files)
			if !hasDiagnostic(result, tc.code, "templates/ci.yaml", tc.path) {
				t.Fatalf("expected diagnostic %s at %s, got %+v", tc.code, tc.path, result.Diagnostics)
			}
		})
	}
}

func TestNotificationRecipientDynamicRolesValidation(t *testing.T) {
	files := defaultFiles(t)
	base := string(files["notifications/rules.yaml"])
	if !strings.Contains(base, "role: pr_author") || !strings.Contains(base, "role: reviewers") {
		t.Fatalf("default notification template missing dynamic PR roles: %s", base)
	}
	compiled, result := Compile(files)
	if !result.Valid {
		t.Fatalf("default dynamic role template invalid: %+v", result.Diagnostics)
	}
	foundAuthor, foundReviewers := false, false
	for _, rule := range compiled.Notifications.Rules {
		for _, recipient := range rule.Recipients {
			if recipient.Role == "pr_author" {
				foundAuthor = true
			}
			if recipient.Role == "reviewers" {
				foundReviewers = true
			}
		}
	}
	if !foundAuthor || !foundReviewers {
		t.Fatalf("compiled policy missing dynamic roles: author=%t reviewers=%t", foundAuthor, foundReviewers)
	}

	// Invalid role is rejected by validation/compiler.
	invalid := strings.Replace(base, "- role: reviewers", "- role: invalid_role", 1)
	if invalid == base {
		t.Fatal("invalid role fixture did not change template")
	}
	files = defaultFiles(t)
	files["notifications/rules.yaml"] = []byte(invalid)
	compiled, result = Compile(files)
	if result.Valid || compiled.SchemaVersion != "" || !hasDiagnostic(result, "invalid_value", "notifications/rules.yaml", "rules[1].recipients[1].role") {
		t.Fatalf("invalid role result valid=%v diagnostics=%+v", result.Valid, result.Diagnostics)
	}

	// Recipient must set exactly one of user/team/role.
	mixed := strings.Replace(base, "      - role: reviewers", "      - user: alice\n        role: pr_author", 1)
	if mixed == base {
		t.Fatal("mixed recipient fixture did not change template")
	}
	files = defaultFiles(t)
	files["notifications/rules.yaml"] = []byte(mixed)
	_, result = Compile(files)
	if result.Valid || !hasDiagnostic(result, "invalid_value", "notifications/rules.yaml", "rules[1].recipients[1]") {
		t.Fatalf("mixed recipient result valid=%v diagnostics=%+v", result.Valid, result.Diagnostics)
	}

	// Existing explicit user/team recipients remain valid.
	legacy := strings.Replace(base, "      - role: pr_author\n      - role: reviewers", "      - user: carol\n      - team: managers", 1)
	files = defaultFiles(t)
	files["notifications/rules.yaml"] = []byte(legacy)
	if _, result = Compile(files); !result.Valid {
		t.Fatalf("legacy user/team recipients rejected: %+v", result.Diagnostics)
	}
}
