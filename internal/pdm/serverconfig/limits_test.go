package serverconfig

import (
	"context"
	"strings"
	"testing"

	"parametron/internal/pdm/gitstore"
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

	noneFile := "version: 1\ndefaults:\n  project:\n    approvals: 1\n    storage_limit_gb: none\n    max_repositories: none\n  user:\n    max_projects: none\n"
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
	for _, want := range []string{"storage_limit_gb: none", "max_repositories: none", "max_projects: none", "role: member"} {
		if !strings.Contains(text, want) {
			t.Fatalf("serialized none missing %q: %s", want, text)
		}
	}
	if strings.Contains(text, "null") {
		t.Fatalf("serialized none contains null: %s", text)
	}
	reparsed, _, err := parseServerYAML(serialized)
	if err != nil || reparsed.Defaults.Project.StorageLimitGB.Value != nil || reparsed.Defaults.User.MaxProjects.Value != nil {
		t.Fatalf("reparse serialized none = %+v err=%v", reparsed.Defaults, err)
	}
}

func TestServerYAMLRejectsEmptyNullAndZeroAndAcceptsNoneForAllThreeLimits(t *testing.T) {
	fields := []struct {
		field string
		yaml  string
	}{
		{"defaults.project.storage_limit_gb", "  project:\n    approvals: 1\n    storage_limit_gb: %s\n"},
		{"defaults.project.max_repositories", "  project:\n    approvals: 1\n    max_repositories: %s\n"},
		{"defaults.user.max_projects", "  project:\n    approvals: 1\n  user:\n    max_projects: %s\n"},
	}
	values := []struct {
		name  string
		value string
	}{
		{"empty", ""},
		{"null", "null"},
		{"tilde null", "~"},
		{"zero", "0"},
	}
	for _, field := range fields {
		for _, value := range values {
			t.Run(field.field+"/"+value.name, func(t *testing.T) {
				content := "version: 1\ndefaults:\n" + strings.Replace(field.yaml, "%s", value.value, 1)
				_, _, err := parseServerYAML([]byte(content))
				if err == nil {
					t.Fatalf("expected parse error for %q", content)
				}
				want := field.field + " must be 1 or more, or none"
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error = %q, want message containing %q", err.Error(), want)
				}
			})
		}
		t.Run(field.field+"/none", func(t *testing.T) {
			content := "version: 1\ndefaults:\n" + strings.Replace(field.yaml, "%s", "none", 1)
			parsed, _, err := parseServerYAML([]byte(content))
			if err != nil {
				t.Fatalf("parse none: %v", err)
			}
			switch field.field {
			case "defaults.project.storage_limit_gb":
				if parsed.Defaults.Project.StorageLimitGB.Value != nil {
					t.Fatalf("storage limit = %v, want none", parsed.Defaults.Project.StorageLimitGB.Value)
				}
			case "defaults.project.max_repositories":
				if parsed.Defaults.Project.MaxRepositories.Value != nil {
					t.Fatalf("max repositories = %v, want none", parsed.Defaults.Project.MaxRepositories.Value)
				}
			case "defaults.user.max_projects":
				if parsed.Defaults.User.MaxProjects.Value != nil {
					t.Fatalf("max projects = %v, want none", parsed.Defaults.User.MaxProjects.Value)
				}
			}
		})
	}
}

func TestSaveThenLoadServerYAMLNoneLimits(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	manager := Load(ctx, dataDir, discardLogger())
	none := func() Limit { return Limit{Set: true} }
	settings := Settings{Defaults: Defaults{
		Project: ProjectDefaults{
			Approvals:       DefaultApprovals,
			StorageLimitGB:  none(),
			MaxRepositories: none(),
		},
		User: UserDefaults{
			Role:        DefaultUserRole,
			MaxProjects: none(),
		},
	}}
	actor := model.User{ID: 1, Username: "admin", Email: "admin@example.test"}
	if err := manager.Save(ctx, actor, settings, nil); err != nil {
		t.Fatalf("Save none settings: %v", err)
	}
	repoDir := RepoPath(dataDir)
	head, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || !exists {
		t.Fatalf("Head = %q exists=%v err=%v", head, exists, err)
	}
	content, err := gitstore.FileContentAtCommit(ctx, repoDir, head, SettingsFile)
	if err != nil {
		t.Fatalf("read saved server.yaml: %v", err)
	}
	text := string(content)
	for _, want := range []string{"storage_limit_gb: none", "max_repositories: none", "max_projects: none"} {
		if !strings.Contains(text, want) {
			t.Fatalf("saved server.yaml missing %q: %s", want, text)
		}
	}
	if strings.Contains(text, "null") {
		t.Fatalf("saved server.yaml contains null: %s", text)
	}
	reloaded := Load(ctx, dataDir, discardLogger())
	loaded := reloaded.Settings()
	if loaded.Defaults.Project.StorageLimitGB.Value != nil || loaded.Defaults.Project.MaxRepositories.Value != nil ||
		loaded.Defaults.User.MaxProjects.Value != nil {
		t.Fatalf("reloaded none limits = %+v", loaded.Defaults)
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
			if !strings.Contains(err.Error(), tc.field+" must be 1 or more, or none") &&
				!strings.Contains(err.Error(), "defaults.user.role must be member or manager") {
				t.Fatalf("error = %q", err.Error())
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
