package serverconfig

import (
	"strings"
	"testing"

	"parametron/internal/pdm/model"
)

func TestParseServerYAMLNewLimitDefaultsAndExplicitNone(t *testing.T) {
	oldFile := "version: 1\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 1\n"
	parsed, _, err := parseServerYAML([]byte(oldFile))
	if err != nil {
		t.Fatalf("parse old file: %v", err)
	}
	if parsed.Defaults.Project.StorageLimitGB.Value == nil || *parsed.Defaults.Project.StorageLimitGB.Value != DefaultStorageLimitGB ||
		parsed.Defaults.Project.MaxRepositories.Value == nil || *parsed.Defaults.Project.MaxRepositories.Value != DefaultMaxRepositories ||
		parsed.Defaults.User.MaxProjects.Value == nil || *parsed.Defaults.User.MaxProjects.Value != DefaultMaxProjects ||
		parsed.Defaults.User.Role != DefaultUserRole {
		t.Fatalf("old file defaults = %+v", parsed.Defaults)
	}

	fullFile := "version: 1\ndefaults:\n  project:\n    approvals: 2\n    storage_limit_gb: 7\n    max_repositories: 9\n  user:\n    role: manager\n    max_projects: 3\n"
	full, _, err := parseServerYAML([]byte(fullFile))
	if err != nil {
		t.Fatalf("parse full file: %v", err)
	}
	if *full.Defaults.Project.StorageLimitGB.Value != 7 || *full.Defaults.Project.MaxRepositories.Value != 9 ||
		*full.Defaults.User.MaxProjects.Value != 3 || full.Defaults.User.Role != model.RoleManager {
		t.Fatalf("full defaults = %+v", full.Defaults)
	}

	noneFile := "version: 1\ndefaults:\n  project:\n    approvals: 1\n    storage_limit_gb: null\n    max_repositories: ~\n  user:\n    max_projects: null\n"
	none, _, err := parseServerYAML([]byte(noneFile))
	if err != nil {
		t.Fatalf("parse explicit none: %v", err)
	}
	if none.Defaults.Project.StorageLimitGB.Value != nil || none.Defaults.Project.MaxRepositories.Value != nil ||
		none.Defaults.User.MaxProjects.Value != nil {
		t.Fatalf("explicit none values = %+v", none.Defaults)
	}
	serialized, err := serializeServerYAML(none, "")
	if err != nil {
		t.Fatalf("serialize none: %v", err)
	}
	text := string(serialized)
	for _, want := range []string{"storage_limit_gb: null", "max_repositories: null", "max_projects: null", "role: member"} {
		if !strings.Contains(text, want) {
			t.Fatalf("serialized none missing %q: %s", want, text)
		}
	}
	reparsed, _, err := parseServerYAML(serialized)
	if err != nil || reparsed.Defaults.Project.StorageLimitGB.Value != nil || reparsed.Defaults.User.MaxProjects.Value != nil {
		t.Fatalf("reparse serialized none = %+v err=%v", reparsed.Defaults, err)
	}
}

func TestValidateSettingsRejectsInvalidLimitsAndRole(t *testing.T) {
	valid := BuiltinSettings()
	if _, err := ValidateSettings(valid); err != nil {
		t.Fatalf("ValidateSettings(builtin): %v", err)
	}
	none := BuiltinSettings()
	none.Defaults.Project.StorageLimitGB = Limit{Set: true}
	none.Defaults.Project.MaxRepositories = Limit{Set: true}
	none.Defaults.User.MaxProjects = Limit{Set: true}
	normalized, err := ValidateSettings(none)
	if err != nil || normalized.Defaults.Project.StorageLimitGB.Value != nil ||
		normalized.Defaults.Project.MaxRepositories.Value != nil || normalized.Defaults.User.MaxProjects.Value != nil {
		t.Fatalf("ValidateSettings(none) = %+v err=%v", normalized.Defaults, err)
	}
	zero, neg := int64(0), int64(-1)
	cases := []struct {
		name     string
		settings Settings
		field    string
	}{
		{"storage zero", Settings{Defaults: Defaults{Project: ProjectDefaults{StorageLimitGB: Limit{Set: true, Value: &zero}}}}, "defaults.project.storage_limit_gb"},
		{"max repositories negative", Settings{Defaults: Defaults{Project: ProjectDefaults{MaxRepositories: Limit{Set: true, Value: &neg}}}}, "defaults.project.max_repositories"},
		{"max projects zero", Settings{Defaults: Defaults{User: UserDefaults{MaxProjects: Limit{Set: true, Value: &zero}}}}, "defaults.user.max_projects"},
		{"admin default role", Settings{Defaults: Defaults{User: UserDefaults{Role: model.RoleAdmin}}}, "defaults.user.role"},
		{"unknown default role", Settings{Defaults: Defaults{User: UserDefaults{Role: "owner"}}}, "defaults.user.role"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateSettings(tc.settings)
			if model.Code(err) != "invalid_request" {
				t.Fatalf("code = %q err=%v", model.Code(err), err)
			}
			details, _ := err.(*model.Error).Details["field"].(string)
			if details != tc.field {
				t.Fatalf("details.field = %q, want %q", details, tc.field)
			}
		})
	}
	invalidYAML := []string{
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n    storage_limit_gb: 0\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n    max_repositories: 0\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    role: admin\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    role: \"\"\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    max_projects: -1\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n    storage_limit_gb: nope\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    unknown: 1\n",
	}
	for _, content := range invalidYAML {
		if _, _, err := parseServerYAML([]byte(content)); err == nil {
			t.Fatalf("expected parse error for %q", content)
		}
	}
}
