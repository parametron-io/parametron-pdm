package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfigTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	old, ok := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
	t.Cleanup(func() {
		if ok {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func TestParseDefaultsAndExistingOverrides(t *testing.T) {
	cfg, err := Parse([]string{"--bootstrap-token", "test-token", "--runner-token", "runner-token"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Addr != DefaultAddr || cfg.DataDir != DefaultDataDir ||
		cfg.BootstrapToken != "test-token" || cfg.RunnerToken != "runner-token" ||
		cfg.DeploymentMode != DefaultDeploymentMode ||
		cfg.ReadHeaderTimeout != DefaultReadHeaderTimeout || cfg.ReadTimeout != DefaultReadTimeout ||
		cfg.WriteTimeout != DefaultWriteTimeout || cfg.IdleTimeout != DefaultIdleTimeout ||
		cfg.ShutdownTimeout != DefaultShutdownTimeout || cfg.MaxRequestBodyBytes != DefaultMaxRequestBodyBytes ||
		cfg.RateLimitPerMinute != DefaultRateLimitPerMinute || cfg.RateLimitBurst != DefaultRateLimitBurst ||
		cfg.PresignKeyFile != filepath.Join(DefaultDataDir, "presign.key") ||
		cfg.NotificationKeyFile != filepath.Join(DefaultDataDir, "notification.key") ||
		!cfg.RunnerLegacyTokenEnabled || cfg.RunnerStaleAfter != DefaultRunnerStaleAfter ||
		cfg.RunnerOfflineAfter != DefaultRunnerOfflineAfter || cfg.JobLeaseDuration != DefaultJobLeaseDuration ||
		cfg.StaleJobPolicy != DefaultStaleJobPolicy || cfg.WebhookAllowHTTP ||
		cfg.WebhookAllowPrivateTargets || cfg.WebhookMaxRedirects != DefaultWebhookMaxRedirects ||
		cfg.SMTPAllowInsecure || cfg.SMTPTimeout != DefaultSMTPTimeout || cfg.SMTPCAFile != "" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	cfg, err = Parse([]string{
		"--addr", "127.0.0.1:9090", "--data-dir", "/tmp/pdm-data",
		"--bootstrap-token", "secret", "--runner-token", "runner-secret",
		"--deployment-mode", "single-node",
		"--read-header-timeout", "5s", "--read-timeout", "20s", "--write-timeout", "30s", "--idle-timeout", "90s",
		"--shutdown-timeout", "7s", "--max-request-body-bytes", "4096",
		"--rate-limit-per-minute", "120", "--rate-limit-burst", "30",
		"--cors-allowed-origins", "https://studio.example,https://studio.example/,http://localhost:3000",
		"--presign-key-file", "/tmp/presign.key", "--notification-key-file", "/tmp/notification.key",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse overrides: %v", err)
	}
	if cfg.Addr != "127.0.0.1:9090" || cfg.DataDir != "/tmp/pdm-data" ||
		cfg.ReadHeaderTimeout != 5*time.Second || cfg.ReadTimeout != 20*time.Second ||
		cfg.WriteTimeout != 30*time.Second || cfg.IdleTimeout != 90*time.Second ||
		cfg.ShutdownTimeout != 7*time.Second || cfg.MaxRequestBodyBytes != 4096 ||
		cfg.RateLimitPerMinute != 120 || cfg.RateLimitBurst != 30 ||
		cfg.PresignKeyFile != "/tmp/presign.key" || cfg.NotificationKeyFile != "/tmp/notification.key" {
		t.Fatalf("unexpected overrides: %+v", cfg)
	}
	if len(cfg.CORSAllowedOrigins) != 2 || cfg.CORSAllowedOrigins[0] != "https://studio.example" ||
		cfg.CORSAllowedOrigins[1] != "http://localhost:3000" {
		t.Fatalf("unexpected normalized CORS origins: %+v", cfg.CORSAllowedOrigins)
	}
}

func TestParseConfigFileEnvAndFlagPrecedenceAndSecretFiles(t *testing.T) {
	dir := t.TempDir()
	bootstrapFile := writeConfigTestFile(t, dir, "bootstrap.secret", "  file-bootstrap-token\n")
	runnerFile := writeConfigTestFile(t, dir, "runner.secret", "file-runner-token\n")
	flagBootstrapFile := writeConfigTestFile(t, dir, "flag-bootstrap.secret", "flag-bootstrap-token\n")
	configPath := writeConfigTestFile(t, dir, "pdm.yaml", `addr: "127.0.0.1:8100"
data_dir: "`+filepath.Join(dir, "data-file")+`"
deployment_mode: "single-node"
bootstrap_token_file: "`+bootstrapFile+`"
runner_token_file: "`+runnerFile+`"
presign_key_file: "`+filepath.Join(dir, "file-presign.key")+`"
notification_key_file: "`+filepath.Join(dir, "file-notification.key")+`"
read_header_timeout: "4s"
read_timeout: "11s"
write_timeout: "12s"
idle_timeout: "44s"
shutdown_timeout: "6s"
max_request_body_bytes: 2048
rate_limit_per_minute: 30
rate_limit_burst: 10
cors_allowed_origins:
  - "https://file.example"
`)
	t.Setenv("PDM_ADDR", "127.0.0.1:8200")
	t.Setenv("PDM_DATA_DIR", filepath.Join(dir, "data-env"))
	t.Setenv("PDM_RUNNER_TOKEN_FILE", runnerFile)
	t.Setenv("PDM_READ_TIMEOUT", "22s")
	t.Setenv("PDM_MAX_REQUEST_BODY_BYTES", "4096")
	t.Setenv("PDM_RATE_LIMIT_PER_MINUTE", "60")
	t.Setenv("PDM_CORS_ALLOWED_ORIGINS", "https://env.example,http://localhost:5173")
	cfg, err := Parse([]string{
		"--config", configPath,
		"--addr", "127.0.0.1:8300",
		"--bootstrap-token-file", flagBootstrapFile,
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse precedence: %v", err)
	}
	if cfg.Addr != "127.0.0.1:8300" || cfg.DataDir != filepath.Join(dir, "data-env") ||
		cfg.BootstrapToken != "flag-bootstrap-token" || cfg.RunnerToken != "file-runner-token" ||
		cfg.ReadHeaderTimeout != 4*time.Second || cfg.ReadTimeout != 22*time.Second ||
		cfg.WriteTimeout != 12*time.Second || cfg.IdleTimeout != 44*time.Second || cfg.ShutdownTimeout != 6*time.Second ||
		cfg.MaxRequestBodyBytes != 4096 || cfg.RateLimitPerMinute != 60 || cfg.RateLimitBurst != 10 ||
		cfg.PresignKeyFile != filepath.Join(dir, "file-presign.key") ||
		cfg.NotificationKeyFile != filepath.Join(dir, "file-notification.key") {
		t.Fatalf("unexpected precedence config: %+v", cfg)
	}
	if len(cfg.CORSAllowedOrigins) != 2 || cfg.CORSAllowedOrigins[0] != "https://env.example" ||
		cfg.CORSAllowedOrigins[1] != "http://localhost:5173" {
		t.Fatalf("env CORS override = %+v", cfg.CORSAllowedOrigins)
	}
}

func TestParseConfigFileOnlyJSONAndWildcard(t *testing.T) {
	dir := t.TempDir()
	bootstrapFile := writeConfigTestFile(t, dir, "bootstrap.secret", "file-bootstrap-token\n")
	runnerFile := writeConfigTestFile(t, dir, "runner.secret", "file-runner-token\n")
	configPath := writeConfigTestFile(t, dir, "pdm.yaml", `addr: "127.0.0.1:8100"
data_dir: "`+filepath.Join(dir, "data-file")+`"
bootstrap_token_file: "`+bootstrapFile+`"
runner_token_file: "`+runnerFile+`"
presign_key_file: "`+filepath.Join(dir, "file-presign.key")+`"
notification_key_file: "`+filepath.Join(dir, "file-notification.key")+`"
read_header_timeout: "4s"
read_timeout: "11s"
write_timeout: "12s"
idle_timeout: "44s"
shutdown_timeout: "6s"
max_request_body_bytes: 2048
rate_limit_per_minute: 30
rate_limit_burst: 10
cors_allowed_origins:
  - "https://file.example"
`)
	cfg, err := Parse([]string{"--config", configPath}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse file-only: %v", err)
	}
	if cfg.Addr != "127.0.0.1:8100" || cfg.BootstrapToken != "file-bootstrap-token" || cfg.RunnerToken != "file-runner-token" ||
		cfg.DataDir != filepath.Join(dir, "data-file") || cfg.MaxRequestBodyBytes != 2048 ||
		cfg.PresignKeyFile != filepath.Join(dir, "file-presign.key") ||
		cfg.NotificationKeyFile != filepath.Join(dir, "file-notification.key") {
		t.Fatalf("unexpected file config: %+v", cfg)
	}
	jsonPath := writeConfigTestFile(t, dir, "pdm.json", `{
  "addr": "127.0.0.1:8400",
  "data_dir": "`+filepath.Join(dir, "data-json")+`",
  "bootstrap_token": "json-bootstrap-token",
  "runner_token": "json-runner-token",
  "cors_allowed_origins": ["*"]
}`)
	cfg, err = Parse([]string{"--config", jsonPath}, &bytes.Buffer{})
	if err != nil || cfg.Addr != "127.0.0.1:8400" || cfg.BootstrapToken != "json-bootstrap-token" ||
		cfg.RunnerToken != "json-runner-token" || len(cfg.CORSAllowedOrigins) != 1 || cfg.CORSAllowedOrigins[0] != "*" {
		t.Fatalf("Parse JSON config = %+v err=%v", cfg, err)
	}
}

func TestParseRejectsUnexpectedArgumentsAndInvalidConfiguration(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.secret")
	empty := writeConfigTestFile(t, dir, "empty.secret", " \n")
	newline := writeConfigTestFile(t, dir, "newline.secret", "line1\nline2\n")
	base := []string{"--bootstrap-token", "boot", "--runner-token", "runner"}
	cases := []struct {
		name string
		args []string
	}{
		{"missing tokens", nil},
		{"missing runner", []string{"--bootstrap-token", "boot"}},
		{"empty runner", []string{"--bootstrap-token", "boot", "--runner-token", "  "}},
		{"extra args", append(append([]string{}, base...), "extra")},
		{"empty addr", append(append([]string{}, base...), "--addr", "  ")},
		{"empty data dir", append(append([]string{}, base...), "--data-dir", "")},
		{"bad topology", append(append([]string{}, base...), "--deployment-mode", "multi-node")},
		{"both bootstrap flags", []string{"--bootstrap-token", "boot", "--bootstrap-token-file", writeConfigTestFile(t, dir, "b.s", "token\n"), "--runner-token", "runner"}},
		{"both runner flags", []string{"--bootstrap-token", "boot", "--runner-token", "runner", "--runner-token-file", writeConfigTestFile(t, dir, "r.s", "token\n")}},
		{"missing bootstrap file", []string{"--bootstrap-token-file", missing, "--runner-token", "runner"}},
		{"empty bootstrap file", []string{"--bootstrap-token-file", empty, "--runner-token", "runner"}},
		{"multiline bootstrap file", []string{"--bootstrap-token-file", newline, "--runner-token", "runner"}},
		{"zero read header timeout", append(append([]string{}, base...), "--read-header-timeout", "0s")},
		{"negative read timeout", append(append([]string{}, base...), "--read-timeout", "-1s")},
		{"negative write timeout", append(append([]string{}, base...), "--write-timeout", "-1s")},
		{"zero idle timeout", append(append([]string{}, base...), "--idle-timeout", "0s")},
		{"zero shutdown timeout", append(append([]string{}, base...), "--shutdown-timeout", "0s")},
		{"non-positive body limit", append(append([]string{}, base...), "--max-request-body-bytes", "0")},
		{"negative rate limit", append(append([]string{}, base...), "--rate-limit-per-minute", "-1")},
		{"missing rate burst", append(append([]string{}, base...), "--rate-limit-per-minute", "10", "--rate-limit-burst", "0")},
		{"invalid cors origin", append(append([]string{}, base...), "--cors-allowed-origins", "not-an-origin")},
		{"cors origin with path", append(append([]string{}, base...), "--cors-allowed-origins", "https://studio.example/path")},
		{"unknown config field", []string{"--config", writeConfigTestFile(t, dir, "unknown.yaml", "addr: ':8080'\nunknown_field: true\n")}},
		{"empty config file", []string{"--config", writeConfigTestFile(t, dir, "empty.yaml", " \n")}},
		{"missing config file", []string{"--config", filepath.Join(dir, "no.yaml")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(tc.args, &bytes.Buffer{}); err == nil {
				t.Fatalf("expected error for %s args=%v", tc.name, tc.args)
			} else if strings.Contains(err.Error(), "runner-secret") || strings.Contains(err.Error(), "boot\n") {
				t.Fatalf("error leaked secret value: %v", err)
			}
		})
	}
}

func TestParseBootstrapTokenOptional(t *testing.T) {
	cfg, err := Parse([]string{"--runner-token", "runner"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse without bootstrap token: %v", err)
	}
	if cfg.BootstrapToken != "" || cfg.BootstrapTokenFile != "" || cfg.RunnerToken != "runner" {
		t.Fatalf("unexpected optional bootstrap config: %+v", cfg)
	}
	cfg, err = Parse([]string{"--runner-legacy-token-enabled=false"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse strict mode without tokens: %v", err)
	}
	if cfg.BootstrapToken != "" || cfg.RunnerToken != "" || cfg.RunnerLegacyTokenEnabled {
		t.Fatalf("unexpected strict no-token config: %+v", cfg)
	}
}

func TestParseEnvSecretConflictAndEnvOnlyTokens(t *testing.T) {
	t.Setenv("PDM_BOOTSTRAP_TOKEN", "env-boot")
	t.Setenv("PDM_BOOTSTRAP_TOKEN_FILE", "/tmp/ignored")
	if _, err := Parse([]string{"--runner-token", "runner"}, &bytes.Buffer{}); err == nil {
		t.Fatal("expected conflict error for both bootstrap env token and token file")
	}
	unsetEnvForTest(t, "PDM_BOOTSTRAP_TOKEN_FILE")
	t.Setenv("PDM_RUNNER_TOKEN", "env-runner")
	cfg, err := Parse(nil, &bytes.Buffer{})
	if err != nil || cfg.BootstrapToken != "env-boot" || cfg.RunnerToken != "env-runner" {
		t.Fatalf("env-only config = %+v err=%v", cfg, err)
	}
}

func TestParseS3ObjectStoreConfigurationAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	secretFile := writeConfigTestFile(t, dir, "s3-secret", "config-s3-secret\n")
	sessionFile := writeConfigTestFile(t, dir, "s3-session", "config-session-token\n")
	envSecretFile := writeConfigTestFile(t, dir, "s3-env-secret", "env-s3-secret\n")
	configPath := writeConfigTestFile(t, dir, "s3.yaml", `object_store: "s3"
s3_endpoint: "minio.internal:9000"
s3_bucket: "pdm-config-bucket"
s3_region: "eu-central-1"
s3_access_key_id: "config-access"
s3_secret_access_key_file: "`+secretFile+`"
s3_session_token_file: "`+sessionFile+`"
s3_path_style: true
s3_use_tls: false
s3_timeout: "12s"
s3_retries: 4
s3_presign_ttl: "10m"
`)
	cfg, err := Parse([]string{"--config", configPath, "--bootstrap-token", "boot", "--runner-token", "runner"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse S3 file: %v", err)
	}
	if cfg.ObjectStoreBackend != "s3" || cfg.S3Endpoint != "http://minio.internal:9000" ||
		cfg.S3Bucket != "pdm-config-bucket" || cfg.S3Region != "eu-central-1" ||
		cfg.S3AccessKeyID != "config-access" || cfg.S3SecretAccessKey != "config-s3-secret" ||
		cfg.S3SessionToken != "config-session-token" || !cfg.S3PathStyle || cfg.S3UseTLS ||
		cfg.S3Timeout != 12*time.Second || cfg.S3Retries != 4 || cfg.S3PresignTTL != 10*time.Minute {
		t.Fatalf("unexpected S3 file config: %+v", cfg)
	}
	if cfg.ObjectStoreBackend == "s3" && strings.Contains(cfg.S3SecretAccessKey, "\n") {
		t.Fatal("secret file token was not trimmed")
	}

	t.Setenv("PDM_S3_BUCKET", "pdm-env-bucket")
	t.Setenv("PDM_S3_ENDPOINT", "https://minio.example.test:9443")
	t.Setenv("PDM_S3_SECRET_ACCESS_KEY_FILE", envSecretFile)
	t.Setenv("PDM_S3_PATH_STYLE", "false")
	t.Setenv("PDM_S3_TIMEOUT", "9s")
	cfg, err = Parse([]string{
		"--config", configPath,
		"--bootstrap-token", "boot", "--runner-token", "runner",
		"--s3-bucket", "pdm-flag-bucket",
		"--s3-retries", "1",
		"--s3-access-key-id", "flag-access",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse S3 precedence: %v", err)
	}
	if cfg.S3Endpoint != "https://minio.example.test:9443" || !cfg.S3UseTLS ||
		cfg.S3Bucket != "pdm-flag-bucket" || cfg.S3SecretAccessKey != "env-s3-secret" ||
		cfg.S3AccessKeyID != "flag-access" || cfg.S3PathStyle || cfg.S3Timeout != 9*time.Second ||
		cfg.S3Retries != 1 {
		t.Fatalf("unexpected S3 precedence config: %+v", cfg)
	}
	// Direct env secret conflicts with env secret file.
	t.Setenv("PDM_S3_SECRET_ACCESS_KEY", "direct-secret")
	if _, err := Parse([]string{
		"--bootstrap-token", "boot", "--runner-token", "runner",
		"--object-store", "s3", "--s3-endpoint", "http://minio", "--s3-bucket", "pdm-bucket",
		"--s3-access-key-id", "access",
	}, &bytes.Buffer{}); err == nil {
		t.Fatal("expected env secret/secret-file conflict")
	}
	unsetEnvForTest(t, "PDM_S3_SECRET_ACCESS_KEY")
	unsetEnvForTest(t, "PDM_S3_SECRET_ACCESS_KEY_FILE")
	for _, key := range []string{"PDM_S3_BUCKET", "PDM_S3_ENDPOINT", "PDM_S3_PATH_STYLE", "PDM_S3_TIMEOUT"} {
		unsetEnvForTest(t, key)
	}
	// Flags alone can configure S3; default presign ttl and region apply.
	cfg, err = Parse([]string{
		"--bootstrap-token", "boot", "--runner-token", "runner",
		"--object-store", "s3", "--s3-endpoint", "http://127.0.0.1:9000", "--s3-bucket", "pdm-bucket",
		"--s3-access-key-id", "access", "--s3-secret-access-key", "secret-value",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse S3 flags: %v", err)
	}
	if cfg.S3Region != DefaultS3Region || cfg.S3Timeout != DefaultS3Timeout ||
		cfg.S3Retries != DefaultS3Retries || cfg.S3PresignTTL != DefaultS3PresignTTL ||
		!cfg.S3PathStyle || cfg.S3UseTLS || cfg.S3Endpoint != "http://127.0.0.1:9000" {
		t.Fatalf("unexpected S3 flag defaults: %+v", cfg)
	}
}

func TestParseRejectsInvalidS3Configuration(t *testing.T) {
	dir := t.TempDir()
	emptySecret := writeConfigTestFile(t, dir, "empty-secret", " \n")
	base := []string{
		"--object-store", "s3", "--s3-endpoint", "http://127.0.0.1:9000", "--s3-bucket", "pdm-bucket",
		"--s3-access-key-id", "access", "--s3-secret-access-key", "secret-value",
	}
	with := func(extra ...string) []string {
		return append(append([]string{}, base...), extra...)
	}
	cases := []struct {
		name string
		args []string
	}{
		{"bad backend", []string{"--object-store", "gcs", "--bootstrap-token", "b", "--runner-token", "r"}},
		{"missing endpoint", []string{"--object-store", "s3", "--s3-bucket", "pdm-bucket", "--s3-access-key-id", "a", "--s3-secret-access-key", "s"}},
		{"missing bucket", []string{"--object-store", "s3", "--s3-endpoint", "http://minio", "--s3-access-key-id", "a", "--s3-secret-access-key", "s"}},
		{"missing access key", []string{"--object-store", "s3", "--s3-endpoint", "http://minio", "--s3-bucket", "pdm-bucket", "--s3-secret-access-key", "s"}},
		{"missing secret", []string{"--object-store", "s3", "--s3-endpoint", "http://minio", "--s3-bucket", "pdm-bucket", "--s3-access-key-id", "a"}},
		{"bad endpoint scheme", with("--s3-endpoint", "ftp://minio")},
		{"endpoint path", with("--s3-endpoint", "http://minio/path")},
		{"endpoint query", with("--s3-endpoint", "http://minio?x=1")},
		{"bad bucket", with("--s3-bucket", "Bad Bucket")},
		{"zero timeout", with("--s3-timeout", "0s")},
		{"negative retries", with("--s3-retries", "-1")},
		{"zero presign ttl", with("--s3-presign-ttl", "0s")},
		{"long presign ttl", with("--s3-presign-ttl", "8d")},
		{"both secret flags", with("--s3-secret-access-key-file", writeConfigTestFile(t, dir, "s3-secret", "secret\n"))},
		{"empty secret file", []string{
			"--object-store", "s3", "--s3-endpoint", "http://minio", "--s3-bucket", "pdm-bucket",
			"--s3-access-key-id", "a", "--s3-secret-access-key-file", emptySecret,
		}},
		{"both session flags", with(
			"--s3-session-token", "token",
			"--s3-session-token-file", writeConfigTestFile(t, dir, "session", "session\n"),
		)},
		{"invalid file secret/session conflict", []string{"--config", writeConfigTestFile(t, dir, "bad.yaml", `object_store: s3
s3_endpoint: "http://minio"
s3_bucket: "pdm-bucket"
s3_access_key_id: "a"
s3_secret_access_key: "direct"
s3_secret_access_key_file: "`+writeConfigTestFile(t, dir, "secret2", "secret\n")+`"
`), "--bootstrap-token", "b", "--runner-token", "r"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(tc.args, &bytes.Buffer{}); err == nil {
				t.Fatalf("expected S3 config error for %s args=%v", tc.name, tc.args)
			} else if strings.Contains(err.Error(), "secret-value") {
				t.Fatalf("error leaked secret: %v", err)
			}
		})
	}
}

func TestParseRunnerLifecycleConfigurationAndStrictMode(t *testing.T) {
	dir := t.TempDir()
	configPath := writeConfigTestFile(t, dir, "runner.yaml", `bootstrap_token: "boot"
runner_token: "strict-file-ignored"
runner_legacy_token_enabled: true
runner_stale_after: "45s"
runner_offline_after: "3m"
job_lease_duration: "12m"
stale_job_policy: "fail"
`)
	cfg, err := Parse([]string{"--config", configPath}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse runner file: %v", err)
	}
	if !cfg.RunnerLegacyTokenEnabled || cfg.RunnerStaleAfter != 45*time.Second ||
		cfg.RunnerOfflineAfter != 3*time.Minute || cfg.JobLeaseDuration != 12*time.Minute || cfg.StaleJobPolicy != "fail" {
		t.Fatalf("unexpected runner file config: %+v", cfg)
	}
	// Env overrides file; strict mode allows omitting the legacy runner token.
	t.Setenv("PDM_RUNNER_TOKEN", "")
	t.Setenv("PDM_RUNNER_TOKEN_FILE", "")
	unsetEnvForTest(t, "PDM_RUNNER_TOKEN")
	unsetEnvForTest(t, "PDM_RUNNER_TOKEN_FILE")
	t.Setenv("PDM_RUNNER_LEGACY_TOKEN_ENABLED", "false")
	t.Setenv("PDM_RUNNER_STALE_AFTER", "20s")
	t.Setenv("PDM_RUNNER_OFFLINE_AFTER", "2m")
	t.Setenv("PDM_JOB_LEASE_DURATION", "7m")
	t.Setenv("PDM_STALE_JOB_POLICY", "requeue")
	cfg, err = Parse([]string{
		"--config", configPath,
		"--stale-job-policy", "fail",
		"--job-lease-duration", "9m",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse strict runner config: %v", err)
	}
	if cfg.RunnerLegacyTokenEnabled || cfg.RunnerStaleAfter != 20*time.Second ||
		cfg.RunnerOfflineAfter != 2*time.Minute || cfg.JobLeaseDuration != 9*time.Minute || cfg.StaleJobPolicy != "fail" {
		t.Fatalf("unexpected strict runner config: %+v", cfg)
	}
	// Flags alone can disable legacy token mode without any runner token.
	unsetEnvForTest(t, "PDM_RUNNER_LEGACY_TOKEN_ENABLED")
	unsetEnvForTest(t, "PDM_RUNNER_STALE_AFTER")
	unsetEnvForTest(t, "PDM_RUNNER_OFFLINE_AFTER")
	unsetEnvForTest(t, "PDM_JOB_LEASE_DURATION")
	unsetEnvForTest(t, "PDM_STALE_JOB_POLICY")
	cfg, err = Parse([]string{
		"--bootstrap-token", "boot", "--runner-legacy-token-enabled=false",
		"--runner-stale-after", "30s", "--runner-offline-after", "4m",
		"--job-lease-duration", "15m", "--stale-job-policy", "requeue",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse strict flags: %v", err)
	}
	if cfg.RunnerLegacyTokenEnabled || cfg.RunnerToken != "" || cfg.RunnerStaleAfter != 30*time.Second ||
		cfg.RunnerOfflineAfter != 4*time.Minute || cfg.JobLeaseDuration != 15*time.Minute || cfg.StaleJobPolicy != "requeue" {
		t.Fatalf("unexpected strict flag config: %+v", cfg)
	}
}

func TestParseRejectsInvalidRunnerLifecycleConfiguration(t *testing.T) {
	base := []string{"--bootstrap-token", "boot", "--runner-token", "runner"}
	with := func(extra ...string) []string { return append(append([]string{}, base...), extra...) }
	cases := []struct {
		name string
		args []string
	}{
		{"invalid policy", with("--stale-job-policy", "cancel")},
		{"zero stale", with("--runner-stale-after", "0s")},
		{"negative stale", with("--runner-stale-after", "-1s")},
		{"zero offline", with("--runner-offline-after", "0s")},
		{"offline before stale", with("--runner-stale-after", "5m", "--runner-offline-after", "1m")},
		{"zero job lease", with("--job-lease-duration", "0s")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(tc.args, &bytes.Buffer{}); err == nil {
				t.Fatalf("expected runner lifecycle config error for %s", tc.name)
			}
		})
	}
}

func TestParseNotificationDeliveryPolicyConfiguration(t *testing.T) {
	dir := t.TempDir()
	configPath := writeConfigTestFile(t, dir, "notify.yaml", `bootstrap_token: "boot"
runner_token: "runner"
webhook_allow_http: true
webhook_allow_private_targets: true
webhook_max_redirects: 2
smtp_allow_insecure: true
smtp_ca_file: "`+filepath.Join(dir, "ca.pem")+`"
smtp_timeout: "15s"
`)
	cfg, err := Parse([]string{"--config", configPath}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse notification policy file: %v", err)
	}
	if !cfg.WebhookAllowHTTP || !cfg.WebhookAllowPrivateTargets || cfg.WebhookMaxRedirects != 2 ||
		!cfg.SMTPAllowInsecure || cfg.SMTPCAFile != filepath.Join(dir, "ca.pem") || cfg.SMTPTimeout != 15*time.Second {
		t.Fatalf("unexpected notification policy file config: %+v", cfg)
	}
	t.Setenv("PDM_WEBHOOK_ALLOW_HTTP", "false")
	t.Setenv("PDM_WEBHOOK_ALLOW_PRIVATE_TARGETS", "false")
	t.Setenv("PDM_WEBHOOK_MAX_REDIRECTS", "3")
	t.Setenv("PDM_SMTP_ALLOW_INSECURE", "false")
	t.Setenv("PDM_SMTP_CA_FILE", "/tmp/env-ca.pem")
	t.Setenv("PDM_SMTP_TIMEOUT", "9s")
	cfg, err = Parse([]string{
		"--config", configPath,
		"--webhook-allow-private-targets",
		"--webhook-max-redirects", "1",
		"--smtp-timeout", "7s",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse notification policy precedence: %v", err)
	}
	if cfg.WebhookAllowHTTP || !cfg.WebhookAllowPrivateTargets || cfg.WebhookMaxRedirects != 1 ||
		cfg.SMTPAllowInsecure || cfg.SMTPCAFile != "/tmp/env-ca.pem" || cfg.SMTPTimeout != 7*time.Second {
		t.Fatalf("unexpected notification policy precedence: %+v", cfg)
	}
}

func TestParseRejectsInvalidNotificationDeliveryPolicy(t *testing.T) {
	base := []string{"--bootstrap-token", "boot", "--runner-token", "runner"}
	with := func(extra ...string) []string { return append(append([]string{}, base...), extra...) }
	for _, args := range [][]string{
		with("--webhook-max-redirects", "-1"),
		with("--webhook-max-redirects", "6"),
		with("--smtp-timeout", "0s"),
		with("--smtp-timeout", "-1s"),
	} {
		if _, err := Parse(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("expected notification policy error for args %v", args)
		}
	}
}
