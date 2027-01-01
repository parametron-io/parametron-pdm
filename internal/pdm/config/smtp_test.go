package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServerSMTPConfigDefaultsFileEnvFlagsAndValidation(t *testing.T) {
	baseArgs := []string{"--bootstrap-token", "boot", "--runner-token", "runner"}
	cfg, err := Parse(baseArgs, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse defaults: %v", err)
	}
	if cfg.SMTPHost != "" || cfg.SMTPPort != 0 || cfg.SMTPFrom != "" || cfg.SMTPUsername != "" || cfg.SMTPPasswordFile != "" || cfg.SMTPPassword != "" {
		t.Fatalf("unexpected default SMTP config: %+v", cfg)
	}

	dir := t.TempDir()
	passwordFile := writeConfigTestFile(t, dir, "smtp-password", " file-smtp-secret \n")
	configPath := writeConfigTestFile(t, dir, "pdm.yaml", `smtp_host: "smtp.file.example"
smtp_port: "2525"
smtp_from: "file@example.test"
smtp_username: "file-user"
smtp_password_file: "`+passwordFile+`"
smtp_timeout: "11s"
`)
	cfg, err = Parse([]string{"--config", configPath, "--bootstrap-token", "boot", "--runner-token", "runner"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse config file SMTP: %v", err)
	}
	if cfg.SMTPHost != "smtp.file.example" || cfg.SMTPPort != 2525 || cfg.SMTPFrom != "file@example.test" ||
		cfg.SMTPUsername != "file-user" || cfg.SMTPPassword != "file-smtp-secret" || cfg.SMTPTimeout != 11*time.Second {
		t.Fatalf("file SMTP config = %+v", cfg)
	}

	envPassword := writeConfigTestFile(t, dir, "env-password", "env-smtp-secret\n")
	t.Setenv("PDM_SMTP_HOST", "smtp.env.example")
	t.Setenv("PDM_SMTP_PORT", "465")
	t.Setenv("PDM_SMTP_FROM", "env@example.test")
	t.Setenv("PDM_SMTP_USERNAME", "env-user")
	t.Setenv("PDM_SMTP_PASSWORD_FILE", envPassword)
	cfg, err = Parse(baseArgs, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse env SMTP: %v", err)
	}
	if cfg.SMTPHost != "smtp.env.example" || cfg.SMTPPort != 465 || cfg.SMTPFrom != "env@example.test" ||
		cfg.SMTPUsername != "env-user" || cfg.SMTPPassword != "env-smtp-secret" {
		t.Fatalf("env SMTP config = %+v", cfg)
	}
	for _, key := range []string{"PDM_SMTP_HOST", "PDM_SMTP_PORT", "PDM_SMTP_FROM", "PDM_SMTP_USERNAME", "PDM_SMTP_PASSWORD_FILE"} {
		_ = os.Unsetenv(key)
	}

	flagPassword := writeConfigTestFile(t, dir, "flag-password", "flag-smtp-secret\n")
	cfg, err = Parse(append(append([]string{}, baseArgs...),
		"--smtp-host", "smtp.flag.example",
		"--smtp-port", "587",
		"--smtp-from", "flag@example.test",
		"--smtp-username", "flag-user",
		"--smtp-password-file", flagPassword,
	), &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse flag SMTP: %v", err)
	}
	if cfg.SMTPHost != "smtp.flag.example" || cfg.SMTPPort != 587 || cfg.SMTPFrom != "flag@example.test" ||
		cfg.SMTPUsername != "flag-user" || cfg.SMTPPassword != "flag-smtp-secret" {
		t.Fatalf("flag SMTP config = %+v", cfg)
	}

	// Without PDM_SMTP_HOST email is simply not set up.
	cfg, err = Parse(baseArgs, &bytes.Buffer{})
	if err != nil || cfg.SMTPHost != "" {
		t.Fatalf("no SMTP host config = %+v err=%v", cfg, err)
	}

	secretValue := "very-secret-smtp-password-value"
	invalid := []struct {
		name string
		args []string
	}{
		{"host without port/from", []string{"--smtp-host", "smtp.example"}},
		{"missing from", []string{"--smtp-host", "smtp.example", "--smtp-port", "587"}},
		{"bad port", []string{"--smtp-host", "smtp.example", "--smtp-port", "70000", "--smtp-from", "a@b"}},
		{"zero port", []string{"--smtp-host", "smtp.example", "--smtp-port", "0", "--smtp-from", "a@b"}},
		{"bad from", []string{"--smtp-host", "smtp.example", "--smtp-port", "587", "--smtp-from", "nope"}},
		{"host whitespace", []string{"--smtp-host", "bad host", "--smtp-port", "587", "--smtp-from", "a@b"}},
		{"username without password file", []string{"--smtp-host", "smtp.example", "--smtp-port", "587", "--smtp-from", "a@b", "--smtp-username", "user"}},
		{"password file without username", []string{"--smtp-host", "smtp.example", "--smtp-port", "587", "--smtp-from", "a@b", "--smtp-password-file", flagPassword}},
		{"missing password file", []string{"--smtp-host", "smtp.example", "--smtp-port", "587", "--smtp-from", "a@b", "--smtp-username", "user", "--smtp-password-file", filepath.Join(dir, "missing")}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(append(append([]string{}, baseArgs...), tc.args...), &bytes.Buffer{})
			if err == nil {
				t.Fatal("expected configuration error")
			}
			if strings.Contains(err.Error(), secretValue) || strings.Contains(err.Error(), "flag-smtp-secret") {
				t.Fatalf("config error leaked secret: %v", err)
			}
		})
	}
	if _, err := Parse(append(append([]string{}, baseArgs...), "--smtp-host", "smtp.example", "--smtp-port", "not-a-port"), &bytes.Buffer{}); err == nil {
		t.Fatal("expected invalid port flag error")
	}
	t.Setenv("PDM_SMTP_PORT", "bad")
	if _, err := Parse(baseArgs, &bytes.Buffer{}); err == nil {
		t.Fatal("expected invalid PDM_SMTP_PORT error")
	}
	_ = os.Remove(passwordFile)
}
