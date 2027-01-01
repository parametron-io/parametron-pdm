package serverconfig

import "testing"

func TestServerYAMLAndSettingsChangeTemporaryPasswordDefault(t *testing.T) {
	parsed, _, err := parseServerYAML([]byte("version: 1\ndefaults:\n  project:\n    approvals: 1\n"))
	if err != nil {
		t.Fatalf("parse old file: %v", err)
	}
	if parsed.Defaults.User.ChangeTemporaryPassword == nil || !*parsed.Defaults.User.ChangeTemporaryPassword {
		t.Fatalf("old file change_temporary_password = %v, want default true", parsed.Defaults.User.ChangeTemporaryPassword)
	}
	full, _, err := parseServerYAML([]byte("version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    change_temporary_password: false\n"))
	if err != nil {
		t.Fatalf("parse explicit false: %v", err)
	}
	if full.Defaults.User.ChangeTemporaryPassword == nil || *full.Defaults.User.ChangeTemporaryPassword {
		t.Fatalf("explicit change_temporary_password = %v, want false", full.Defaults.User.ChangeTemporaryPassword)
	}
	settings := BuiltinSettings()
	falseValue := false
	settings.Defaults.User.ChangeTemporaryPassword = &falseValue
	normalized, err := ValidateSettings(settings)
	if err != nil || normalized.Defaults.User.ChangeTemporaryPassword == nil || *normalized.Defaults.User.ChangeTemporaryPassword {
		t.Fatalf("ValidateSettings false = %+v err=%v", normalized.Defaults.User.ChangeTemporaryPassword, err)
	}
	if _, _, err := parseServerYAML([]byte("version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    change_temporary_password: yes\n")); err == nil {
		t.Fatal("expected invalid change_temporary_password to be rejected")
	}
}
