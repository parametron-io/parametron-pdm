package config

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DefaultAddr                = ":8080"
	DefaultDataDir             = "./data"
	DefaultDeploymentMode      = "single-node"
	DefaultReadHeaderTimeout   = 10 * time.Second
	DefaultReadTimeout         = 30 * time.Second
	DefaultWriteTimeout        = 0
	DefaultIdleTimeout         = 120 * time.Second
	DefaultShutdownTimeout     = 15 * time.Second
	DefaultMaxRequestBodyBytes = 1 << 20
	MaxRequestBodyBytesLimit   = 64 << 20
	DefaultRateLimitPerMinute  = 0
	DefaultRateLimitBurst      = 60
	DefaultObjectStoreBackend  = "local"
	DefaultS3Region            = "us-east-1"
	DefaultS3Timeout           = 30 * time.Second
	DefaultS3Retries           = 3
	DefaultS3PresignTTL        = 15 * time.Minute
	S3PresignTTLLimit          = 7 * 24 * time.Hour
	DefaultRunnerStaleAfter    = 90 * time.Second
	DefaultRunnerOfflineAfter  = 5 * time.Minute
	DefaultJobLeaseDuration    = 30 * time.Minute
	DefaultStaleJobPolicy      = "requeue"
	DefaultWebhookMaxRedirects = 0
	DefaultSMTPTimeout         = 20 * time.Second

	// BootstrapUsername and BootstrapEmail define the fixed Phase 1 bootstrap
	// identity. The bootstrap identity is created idempotently at server start.
	BootstrapUsername = "admin"
	BootstrapEmail    = "admin@parametron.local"

	maxSecretFileBytes = 8192
)

// Config holds the PDM server startup configuration.
type Config struct {
	ConfigFile                 string
	Addr                       string
	DataDir                    string
	BackupDir                  string
	DeploymentMode             string
	BootstrapToken             string
	BootstrapTokenFile         string
	RunnerToken                string
	RunnerTokenFile            string
	PresignKeyFile             string
	NotificationKeyFile        string
	ReadHeaderTimeout          time.Duration
	ReadTimeout                time.Duration
	WriteTimeout               time.Duration
	IdleTimeout                time.Duration
	ShutdownTimeout            time.Duration
	MaxRequestBodyBytes        int64
	RateLimitPerMinute         int
	RateLimitBurst             int
	CORSAllowedOrigins         []string
	ObjectStoreBackend         string
	S3Endpoint                 string
	S3Bucket                   string
	S3Region                   string
	S3AccessKeyID              string
	S3SecretAccessKey          string
	S3SecretAccessKeyFile      string
	S3SessionToken             string
	S3SessionTokenFile         string
	S3PathStyle                bool
	S3UseTLS                   bool
	S3Timeout                  time.Duration
	S3Retries                  int
	S3PresignTTL               time.Duration
	RunnerLegacyTokenEnabled   bool
	RunnerStaleAfter           time.Duration
	RunnerOfflineAfter         time.Duration
	JobLeaseDuration           time.Duration
	StaleJobPolicy             string
	WebhookAllowHTTP           bool
	WebhookAllowPrivateTargets bool
	WebhookMaxRedirects        int
	SMTPAllowInsecure          bool
	SMTPCAFile                 string
	SMTPTimeout                time.Duration
	SMTPHost                   string
	SMTPPort                   int
	SMTPFrom                   string
	SMTPUsername               string
	SMTPPassword               string
	SMTPPasswordFile           string
	Help                       bool
}

type fileConfig struct {
	Addr                       *string   `yaml:"addr"`
	DataDir                    *string   `yaml:"data_dir"`
	BackupDir                  *string   `yaml:"backup_dir"`
	DeploymentMode             *string   `yaml:"deployment_mode"`
	BootstrapToken             *string   `yaml:"bootstrap_token"`
	BootstrapTokenFile         *string   `yaml:"bootstrap_token_file"`
	RunnerToken                *string   `yaml:"runner_token"`
	RunnerTokenFile            *string   `yaml:"runner_token_file"`
	PresignKeyFile             *string   `yaml:"presign_key_file"`
	NotificationKeyFile        *string   `yaml:"notification_key_file"`
	ReadHeaderTimeout          *string   `yaml:"read_header_timeout"`
	ReadTimeout                *string   `yaml:"read_timeout"`
	WriteTimeout               *string   `yaml:"write_timeout"`
	IdleTimeout                *string   `yaml:"idle_timeout"`
	ShutdownTimeout            *string   `yaml:"shutdown_timeout"`
	MaxRequestBodyBytes        *int64    `yaml:"max_request_body_bytes"`
	RateLimitPerMinute         *int      `yaml:"rate_limit_per_minute"`
	RateLimitBurst             *int      `yaml:"rate_limit_burst"`
	CORSAllowedOrigins         []string  `yaml:"cors_allowed_origins"`
	ObjectStoreBackend         *string   `yaml:"object_store"`
	S3Endpoint                 *string   `yaml:"s3_endpoint"`
	S3Bucket                   *string   `yaml:"s3_bucket"`
	S3Region                   *string   `yaml:"s3_region"`
	S3AccessKeyID              *string   `yaml:"s3_access_key_id"`
	S3SecretAccessKey          *string   `yaml:"s3_secret_access_key"`
	S3SecretAccessKeyFile      *string   `yaml:"s3_secret_access_key_file"`
	S3SessionToken             *string   `yaml:"s3_session_token"`
	S3SessionTokenFile         *string   `yaml:"s3_session_token_file"`
	S3PathStyle                *bool     `yaml:"s3_path_style"`
	S3UseTLS                   *bool     `yaml:"s3_use_tls"`
	S3Timeout                  *string   `yaml:"s3_timeout"`
	S3Retries                  *int      `yaml:"s3_retries"`
	S3PresignTTL               *string   `yaml:"s3_presign_ttl"`
	RunnerLegacyTokenEnabled   *bool     `yaml:"runner_legacy_token_enabled"`
	RunnerStaleAfter           *string   `yaml:"runner_stale_after"`
	RunnerOfflineAfter         *string   `yaml:"runner_offline_after"`
	JobLeaseDuration           *string   `yaml:"job_lease_duration"`
	StaleJobPolicy             *string   `yaml:"stale_job_policy"`
	WebhookAllowHTTP           *bool     `yaml:"webhook_allow_http"`
	WebhookAllowPrivateTargets *bool     `yaml:"webhook_allow_private_targets"`
	WebhookMaxRedirects        *int      `yaml:"webhook_max_redirects"`
	SMTPAllowInsecure          *bool     `yaml:"smtp_allow_insecure"`
	SMTPCAFile                 *string   `yaml:"smtp_ca_file"`
	SMTPTimeout                *string   `yaml:"smtp_timeout"`
	SMTPHost                   *string   `yaml:"smtp_host"`
	SMTPPort                   yaml.Node `yaml:"smtp_port"`
	SMTPFrom                   *string   `yaml:"smtp_from"`
	SMTPUsername               *string   `yaml:"smtp_username"`
	SMTPPasswordFile           *string   `yaml:"smtp_password_file"`
}

func defaultConfig() Config {
	return Config{
		Addr:                     DefaultAddr,
		DataDir:                  DefaultDataDir,
		DeploymentMode:           DefaultDeploymentMode,
		ReadHeaderTimeout:        DefaultReadHeaderTimeout,
		ReadTimeout:              DefaultReadTimeout,
		WriteTimeout:             DefaultWriteTimeout,
		IdleTimeout:              DefaultIdleTimeout,
		ShutdownTimeout:          DefaultShutdownTimeout,
		MaxRequestBodyBytes:      DefaultMaxRequestBodyBytes,
		RateLimitPerMinute:       DefaultRateLimitPerMinute,
		RateLimitBurst:           DefaultRateLimitBurst,
		CORSAllowedOrigins:       []string{},
		ObjectStoreBackend:       DefaultObjectStoreBackend,
		S3Region:                 DefaultS3Region,
		S3PathStyle:              true,
		S3UseTLS:                 true,
		S3Timeout:                DefaultS3Timeout,
		S3Retries:                DefaultS3Retries,
		S3PresignTTL:             DefaultS3PresignTTL,
		RunnerLegacyTokenEnabled: true,
		RunnerStaleAfter:         DefaultRunnerStaleAfter,
		RunnerOfflineAfter:       DefaultRunnerOfflineAfter,
		JobLeaseDuration:         DefaultJobLeaseDuration,
		StaleJobPolicy:           DefaultStaleJobPolicy,
		WebhookMaxRedirects:      DefaultWebhookMaxRedirects,
		SMTPTimeout:              DefaultSMTPTimeout,
	}
}

// Parse parses defaults, optional config file, environment variables, and
// explicitly supplied command-line flags in that precedence order (flags win).
func Parse(args []string, output io.Writer) (Config, error) {
	flagCfg := defaultConfig()
	flags := flag.NewFlagSet("parametron-pdm", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&flagCfg.ConfigFile, "config", "", "Optional YAML/JSON configuration file")
	flags.StringVar(&flagCfg.Addr, "addr", flagCfg.Addr, "HTTP listen address")
	flags.StringVar(&flagCfg.DataDir, "data-dir", flagCfg.DataDir, "PDM data directory (SQLite database, bare Git repositories, object storage)")
	flags.StringVar(&flagCfg.BackupDir, "backup-dir", flagCfg.BackupDir, "PDM backup directory (must be outside the data directory)")
	flags.StringVar(&flagCfg.DeploymentMode, "deployment-mode", flagCfg.DeploymentMode, "Deployment topology (single-node)")
	flags.StringVar(&flagCfg.BootstrapToken, "bootstrap-token", "", "Initial break-glass bootstrap bearer token (prefer --bootstrap-token-file or env)")
	flags.StringVar(&flagCfg.BootstrapTokenFile, "bootstrap-token-file", "", "File containing the initial break-glass bootstrap bearer token")
	flags.StringVar(&flagCfg.RunnerToken, "runner-token", "", "Bearer token for Parametron-Native Runner endpoints (prefer --runner-token-file or env)")
	flags.StringVar(&flagCfg.RunnerTokenFile, "runner-token-file", "", "File containing the runner protocol bearer token")
	flags.StringVar(&flagCfg.PresignKeyFile, "presign-key-file", "", "Presign HMAC key file (defaults to <data-dir>/presign.key)")
	flags.StringVar(&flagCfg.NotificationKeyFile, "notification-key-file", "", "Notification encryption key file (defaults to <data-dir>/notification.key)")
	flags.DurationVar(&flagCfg.ReadHeaderTimeout, "read-header-timeout", flagCfg.ReadHeaderTimeout, "HTTP ReadHeaderTimeout")
	flags.DurationVar(&flagCfg.ReadTimeout, "read-timeout", flagCfg.ReadTimeout, "HTTP ReadTimeout")
	flags.DurationVar(&flagCfg.WriteTimeout, "write-timeout", flagCfg.WriteTimeout, "HTTP WriteTimeout (0 preserves SSE streaming)")
	flags.DurationVar(&flagCfg.IdleTimeout, "idle-timeout", flagCfg.IdleTimeout, "HTTP IdleTimeout")
	flags.DurationVar(&flagCfg.ShutdownTimeout, "shutdown-timeout", flagCfg.ShutdownTimeout, "Graceful HTTP shutdown timeout")
	flags.Int64Var(&flagCfg.MaxRequestBodyBytes, "max-request-body-bytes", flagCfg.MaxRequestBodyBytes, "Maximum HTTP request body size in bytes")
	flags.IntVar(&flagCfg.RateLimitPerMinute, "rate-limit-per-minute", flagCfg.RateLimitPerMinute, "Per-client-IP HTTP request limit per minute (0 disables)")
	flags.IntVar(&flagCfg.RateLimitBurst, "rate-limit-burst", flagCfg.RateLimitBurst, "Per-client-IP rate-limit token bucket burst")
	corsDefault := ""
	flags.StringVar(&corsDefault, "cors-allowed-origins", "", "Comma-separated allowed CORS origins (exact origins or *)")
	flags.StringVar(&flagCfg.ObjectStoreBackend, "object-store", flagCfg.ObjectStoreBackend, "Object storage backend (local|s3)")
	flags.StringVar(&flagCfg.S3Endpoint, "s3-endpoint", "", "S3-compatible endpoint URL or host:port")
	flags.StringVar(&flagCfg.S3Bucket, "s3-bucket", "", "S3-compatible bucket name")
	flags.StringVar(&flagCfg.S3Region, "s3-region", flagCfg.S3Region, "S3-compatible signing region")
	flags.StringVar(&flagCfg.S3AccessKeyID, "s3-access-key-id", "", "S3 access key id (prefer secret references for secret keys)")
	flags.StringVar(&flagCfg.S3SecretAccessKey, "s3-secret-access-key", "", "S3 secret access key (prefer --s3-secret-access-key-file or env)")
	flags.StringVar(&flagCfg.S3SecretAccessKeyFile, "s3-secret-access-key-file", "", "File containing the S3 secret access key")
	flags.StringVar(&flagCfg.S3SessionToken, "s3-session-token", "", "S3 session token (prefer --s3-session-token-file or env)")
	flags.StringVar(&flagCfg.S3SessionTokenFile, "s3-session-token-file", "", "File containing the S3 session token")
	flags.BoolVar(&flagCfg.S3PathStyle, "s3-path-style", flagCfg.S3PathStyle, "Use path-style S3 addressing")
	flags.BoolVar(&flagCfg.S3UseTLS, "s3-use-tls", flagCfg.S3UseTLS, "Use TLS when S3 endpoint has no scheme")
	flags.DurationVar(&flagCfg.S3Timeout, "s3-timeout", flagCfg.S3Timeout, "S3 per-request timeout")
	flags.IntVar(&flagCfg.S3Retries, "s3-retries", flagCfg.S3Retries, "S3 retry attempts for transient failures")
	flags.DurationVar(&flagCfg.S3PresignTTL, "s3-presign-ttl", flagCfg.S3PresignTTL, "S3 presigned URL lifetime")
	flags.BoolVar(&flagCfg.RunnerLegacyTokenEnabled, "runner-legacy-token-enabled", flagCfg.RunnerLegacyTokenEnabled, "Allow the shared legacy runner token during migration")
	flags.DurationVar(&flagCfg.RunnerStaleAfter, "runner-stale-after", flagCfg.RunnerStaleAfter, "Heartbeat age before runner becomes stale")
	flags.DurationVar(&flagCfg.RunnerOfflineAfter, "runner-offline-after", flagCfg.RunnerOfflineAfter, "Heartbeat age before runner becomes offline")
	flags.DurationVar(&flagCfg.JobLeaseDuration, "job-lease-duration", flagCfg.JobLeaseDuration, "Job token/lease duration")
	flags.StringVar(&flagCfg.StaleJobPolicy, "stale-job-policy", flagCfg.StaleJobPolicy, "Recovery policy for running jobs of stale/offline runners (requeue|fail)")
	flags.BoolVar(&flagCfg.WebhookAllowHTTP, "webhook-allow-http", flagCfg.WebhookAllowHTTP, "Allow plaintext http webhook destinations")
	flags.BoolVar(&flagCfg.WebhookAllowPrivateTargets, "webhook-allow-private-targets", flagCfg.WebhookAllowPrivateTargets, "Allow webhook loopback/private/link-local destinations (metadata targets remain denied)")
	flags.IntVar(&flagCfg.WebhookMaxRedirects, "webhook-max-redirects", flagCfg.WebhookMaxRedirects, "Maximum webhook redirects (0 denies redirects, max 5)")
	flags.BoolVar(&flagCfg.SMTPAllowInsecure, "smtp-allow-insecure", flagCfg.SMTPAllowInsecure, "Allow explicit email use_tls=false (development only; insecure default is rejected)")
	flags.StringVar(&flagCfg.SMTPCAFile, "smtp-ca-file", "", "Optional PEM CA bundle for SMTP TLS verification")
	flags.DurationVar(&flagCfg.SMTPTimeout, "smtp-timeout", flagCfg.SMTPTimeout, "SMTP delivery timeout")
	flags.StringVar(&flagCfg.SMTPHost, "smtp-host", "", "Server-wide SMTP host for admin email checks and tests")
	flags.IntVar(&flagCfg.SMTPPort, "smtp-port", flagCfg.SMTPPort, "Server-wide SMTP port")
	flags.StringVar(&flagCfg.SMTPFrom, "smtp-from", "", "Server-wide SMTP sender address")
	flags.StringVar(&flagCfg.SMTPUsername, "smtp-username", "", "Server-wide SMTP username")
	flags.StringVar(&flagCfg.SMTPPasswordFile, "smtp-password-file", "", "File containing the server-wide SMTP password")
	flags.BoolVar(&flagCfg.Help, "help", false, "Print help and exit")

	if err := flags.Parse(args); err != nil {
		return Config{}, err
	}
	if flagCfg.Help {
		flags.Usage()
		return flagCfg, nil
	}
	if flags.NArg() > 0 {
		return Config{}, errors.New("unexpected arguments: " + strings.Join(flags.Args(), " "))
	}
	visited := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { visited[f.Name] = true })

	final := defaultConfig()
	configPath := ""
	if visited["config"] {
		configPath = flagCfg.ConfigFile
	} else if value, ok := os.LookupEnv("PDM_CONFIG"); ok {
		configPath = strings.TrimSpace(value)
	}
	if strings.TrimSpace(configPath) != "" {
		fileCfg, err := loadConfigFile(configPath)
		if err != nil {
			return Config{}, err
		}
		applyFileConfig(&final, fileCfg)
	}
	if err := applyEnvConfig(&final, os.LookupEnv); err != nil {
		return Config{}, err
	}
	if err := applyFlagOverrides(&final, flagCfg, visited, corsDefault); err != nil {
		return Config{}, err
	}
	if err := resolveConfig(&final); err != nil {
		return Config{}, err
	}
	return final, nil
}

func loadConfigFile(path string) (fileConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return fileConfig{}, fmt.Errorf("config file could not be read: %s", path)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return fileConfig{}, fmt.Errorf("config file is empty: %s", path)
	}
	var parsed fileConfig
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&parsed); err != nil {
		return fileConfig{}, fmt.Errorf("config file is invalid: %s", path)
	}
	return parsed, nil
}

func applyFileConfig(cfg *Config, file fileConfig) {
	if file.Addr != nil {
		cfg.Addr = strings.TrimSpace(*file.Addr)
	}
	if file.DataDir != nil {
		cfg.DataDir = strings.TrimSpace(*file.DataDir)
	}
	if file.BackupDir != nil {
		cfg.BackupDir = strings.TrimSpace(*file.BackupDir)
	}
	if file.DeploymentMode != nil {
		cfg.DeploymentMode = strings.TrimSpace(*file.DeploymentMode)
	}
	if file.BootstrapToken != nil {
		cfg.BootstrapToken = strings.TrimSpace(*file.BootstrapToken)
	}
	if file.BootstrapTokenFile != nil {
		cfg.BootstrapTokenFile = strings.TrimSpace(*file.BootstrapTokenFile)
	}
	if file.RunnerToken != nil {
		cfg.RunnerToken = strings.TrimSpace(*file.RunnerToken)
	}
	if file.RunnerTokenFile != nil {
		cfg.RunnerTokenFile = strings.TrimSpace(*file.RunnerTokenFile)
	}
	if file.PresignKeyFile != nil {
		cfg.PresignKeyFile = strings.TrimSpace(*file.PresignKeyFile)
	}
	if file.NotificationKeyFile != nil {
		cfg.NotificationKeyFile = strings.TrimSpace(*file.NotificationKeyFile)
	}
	for _, entry := range []struct {
		raw    *string
		target *time.Duration
	}{
		{file.ReadHeaderTimeout, &cfg.ReadHeaderTimeout},
		{file.ReadTimeout, &cfg.ReadTimeout},
		{file.WriteTimeout, &cfg.WriteTimeout},
		{file.IdleTimeout, &cfg.IdleTimeout},
		{file.ShutdownTimeout, &cfg.ShutdownTimeout},
	} {
		if entry.raw != nil {
			if parsed, err := time.ParseDuration(strings.TrimSpace(*entry.raw)); err == nil {
				*entry.target = parsed
			} else {
				*entry.target = -1 // preserve an invalid sentinel so validation fails below
			}
		}
	}
	if file.MaxRequestBodyBytes != nil {
		cfg.MaxRequestBodyBytes = *file.MaxRequestBodyBytes
	}
	if file.RateLimitPerMinute != nil {
		cfg.RateLimitPerMinute = *file.RateLimitPerMinute
	}
	if file.RateLimitBurst != nil {
		cfg.RateLimitBurst = *file.RateLimitBurst
	}
	if file.CORSAllowedOrigins != nil {
		cfg.CORSAllowedOrigins = append([]string{}, file.CORSAllowedOrigins...)
	}
	if file.ObjectStoreBackend != nil {
		cfg.ObjectStoreBackend = strings.TrimSpace(*file.ObjectStoreBackend)
	}
	for _, entry := range []struct {
		raw    *string
		target *string
	}{
		{file.S3Endpoint, &cfg.S3Endpoint},
		{file.S3Bucket, &cfg.S3Bucket},
		{file.S3Region, &cfg.S3Region},
		{file.S3AccessKeyID, &cfg.S3AccessKeyID},
		{file.S3SecretAccessKey, &cfg.S3SecretAccessKey},
		{file.S3SecretAccessKeyFile, &cfg.S3SecretAccessKeyFile},
		{file.S3SessionToken, &cfg.S3SessionToken},
		{file.S3SessionTokenFile, &cfg.S3SessionTokenFile},
	} {
		if entry.raw != nil {
			*entry.target = strings.TrimSpace(*entry.raw)
		}
	}
	if file.S3PathStyle != nil {
		cfg.S3PathStyle = *file.S3PathStyle
	}
	if file.S3UseTLS != nil {
		cfg.S3UseTLS = *file.S3UseTLS
	}
	for _, entry := range []struct {
		raw    *string
		target *time.Duration
	}{
		{file.S3Timeout, &cfg.S3Timeout},
		{file.S3PresignTTL, &cfg.S3PresignTTL},
	} {
		if entry.raw != nil {
			if parsed, err := time.ParseDuration(strings.TrimSpace(*entry.raw)); err == nil {
				*entry.target = parsed
			} else {
				*entry.target = -1
			}
		}
	}
	if file.S3Retries != nil {
		cfg.S3Retries = *file.S3Retries
	}
	if file.RunnerLegacyTokenEnabled != nil {
		cfg.RunnerLegacyTokenEnabled = *file.RunnerLegacyTokenEnabled
	}
	for _, entry := range []struct {
		raw    *string
		target *time.Duration
	}{
		{file.RunnerStaleAfter, &cfg.RunnerStaleAfter},
		{file.RunnerOfflineAfter, &cfg.RunnerOfflineAfter},
		{file.JobLeaseDuration, &cfg.JobLeaseDuration},
	} {
		if entry.raw != nil {
			if parsed, err := time.ParseDuration(strings.TrimSpace(*entry.raw)); err == nil {
				*entry.target = parsed
			} else {
				*entry.target = -1
			}
		}
	}
	if file.StaleJobPolicy != nil {
		cfg.StaleJobPolicy = strings.TrimSpace(*file.StaleJobPolicy)
	}
	if file.WebhookAllowHTTP != nil {
		cfg.WebhookAllowHTTP = *file.WebhookAllowHTTP
	}
	if file.WebhookAllowPrivateTargets != nil {
		cfg.WebhookAllowPrivateTargets = *file.WebhookAllowPrivateTargets
	}
	if file.WebhookMaxRedirects != nil {
		cfg.WebhookMaxRedirects = *file.WebhookMaxRedirects
	}
	if file.SMTPAllowInsecure != nil {
		cfg.SMTPAllowInsecure = *file.SMTPAllowInsecure
	}
	if file.SMTPCAFile != nil {
		cfg.SMTPCAFile = strings.TrimSpace(*file.SMTPCAFile)
	}
	if file.SMTPTimeout != nil {
		if parsed, err := time.ParseDuration(strings.TrimSpace(*file.SMTPTimeout)); err == nil {
			cfg.SMTPTimeout = parsed
		} else {
			cfg.SMTPTimeout = -1
		}
	}
	if file.SMTPHost != nil {
		cfg.SMTPHost = strings.TrimSpace(*file.SMTPHost)
	}
	if file.SMTPPort.Kind != 0 {
		if parsed, err := strconv.Atoi(strings.TrimSpace(file.SMTPPort.Value)); err == nil {
			cfg.SMTPPort = parsed
		} else {
			cfg.SMTPPort = -1
		}
	}
	if file.SMTPFrom != nil {
		cfg.SMTPFrom = strings.TrimSpace(*file.SMTPFrom)
	}
	if file.SMTPUsername != nil {
		cfg.SMTPUsername = strings.TrimSpace(*file.SMTPUsername)
	}
	if file.SMTPPasswordFile != nil {
		cfg.SMTPPasswordFile = strings.TrimSpace(*file.SMTPPasswordFile)
	}
}

func envString(lookup func(string) (string, bool), key string) (string, bool) {
	value, ok := lookup(key)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(value), true
}

func applyEnvConfig(cfg *Config, lookup func(string) (string, bool)) error {
	if value, ok := envString(lookup, "PDM_ADDR"); ok {
		cfg.Addr = value
	}
	if value, ok := envString(lookup, "PDM_DATA_DIR"); ok {
		cfg.DataDir = value
	}
	if value, ok := envString(lookup, "PDM_BACKUP_DIR"); ok {
		cfg.BackupDir = value
	}
	if value, ok := envString(lookup, "PDM_DEPLOYMENT_MODE"); ok {
		cfg.DeploymentMode = value
	}
	if err := applySecretEnv(lookup, "PDM_BOOTSTRAP_TOKEN", "PDM_BOOTSTRAP_TOKEN_FILE", &cfg.BootstrapToken, &cfg.BootstrapTokenFile); err != nil {
		return err
	}
	if err := applySecretEnv(lookup, "PDM_RUNNER_TOKEN", "PDM_RUNNER_TOKEN_FILE", &cfg.RunnerToken, &cfg.RunnerTokenFile); err != nil {
		return err
	}
	if value, ok := envString(lookup, "PDM_PRESIGN_KEY_FILE"); ok {
		cfg.PresignKeyFile = value
	}
	if value, ok := envString(lookup, "PDM_NOTIFICATION_KEY_FILE"); ok {
		cfg.NotificationKeyFile = value
	}
	for _, entry := range []struct {
		env    string
		target *time.Duration
	}{
		{"PDM_READ_HEADER_TIMEOUT", &cfg.ReadHeaderTimeout},
		{"PDM_READ_TIMEOUT", &cfg.ReadTimeout},
		{"PDM_WRITE_TIMEOUT", &cfg.WriteTimeout},
		{"PDM_IDLE_TIMEOUT", &cfg.IdleTimeout},
		{"PDM_SHUTDOWN_TIMEOUT", &cfg.ShutdownTimeout},
	} {
		if value, ok := envString(lookup, entry.env); ok {
			parsed, err := time.ParseDuration(value)
			if err != nil {
				return fmt.Errorf("%s must be a valid duration", entry.env)
			}
			*entry.target = parsed
		}
	}
	if value, ok := envString(lookup, "PDM_MAX_REQUEST_BODY_BYTES"); ok {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return errors.New("PDM_MAX_REQUEST_BODY_BYTES must be an integer")
		}
		cfg.MaxRequestBodyBytes = parsed
	}
	if value, ok := envString(lookup, "PDM_RATE_LIMIT_PER_MINUTE"); ok {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return errors.New("PDM_RATE_LIMIT_PER_MINUTE must be an integer")
		}
		cfg.RateLimitPerMinute = parsed
	}
	if value, ok := envString(lookup, "PDM_RATE_LIMIT_BURST"); ok {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return errors.New("PDM_RATE_LIMIT_BURST must be an integer")
		}
		cfg.RateLimitBurst = parsed
	}
	if value, ok := envString(lookup, "PDM_CORS_ALLOWED_ORIGINS"); ok {
		cfg.CORSAllowedOrigins = splitOrigins(value)
	}
	if value, ok := envString(lookup, "PDM_OBJECT_STORE"); ok {
		cfg.ObjectStoreBackend = value
	}
	for _, entry := range []struct {
		env    string
		target *string
	}{
		{"PDM_S3_ENDPOINT", &cfg.S3Endpoint},
		{"PDM_S3_BUCKET", &cfg.S3Bucket},
		{"PDM_S3_REGION", &cfg.S3Region},
		{"PDM_S3_ACCESS_KEY_ID", &cfg.S3AccessKeyID},
	} {
		if value, ok := envString(lookup, entry.env); ok {
			*entry.target = value
		}
	}
	if err := applySecretEnv(lookup, "PDM_S3_SECRET_ACCESS_KEY", "PDM_S3_SECRET_ACCESS_KEY_FILE", &cfg.S3SecretAccessKey, &cfg.S3SecretAccessKeyFile); err != nil {
		return err
	}
	if err := applySecretEnv(lookup, "PDM_S3_SESSION_TOKEN", "PDM_S3_SESSION_TOKEN_FILE", &cfg.S3SessionToken, &cfg.S3SessionTokenFile); err != nil {
		return err
	}
	if value, ok := envString(lookup, "PDM_S3_PATH_STYLE"); ok {
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return errors.New("PDM_S3_PATH_STYLE must be a boolean")
		}
		cfg.S3PathStyle = parsed
	}
	if value, ok := envString(lookup, "PDM_S3_USE_TLS"); ok {
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return errors.New("PDM_S3_USE_TLS must be a boolean")
		}
		cfg.S3UseTLS = parsed
	}
	if value, ok := envString(lookup, "PDM_S3_TIMEOUT"); ok {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return errors.New("PDM_S3_TIMEOUT must be a valid duration")
		}
		cfg.S3Timeout = parsed
	}
	if value, ok := envString(lookup, "PDM_S3_RETRIES"); ok {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return errors.New("PDM_S3_RETRIES must be an integer")
		}
		cfg.S3Retries = parsed
	}
	if value, ok := envString(lookup, "PDM_S3_PRESIGN_TTL"); ok {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return errors.New("PDM_S3_PRESIGN_TTL must be a valid duration")
		}
		cfg.S3PresignTTL = parsed
	}
	if value, ok := envString(lookup, "PDM_RUNNER_LEGACY_TOKEN_ENABLED"); ok {
		parsed, err := strconv.ParseBool(value)
		if err != nil {
			return errors.New("PDM_RUNNER_LEGACY_TOKEN_ENABLED must be a boolean")
		}
		cfg.RunnerLegacyTokenEnabled = parsed
	}
	for _, entry := range []struct {
		env    string
		target *time.Duration
	}{
		{"PDM_RUNNER_STALE_AFTER", &cfg.RunnerStaleAfter},
		{"PDM_RUNNER_OFFLINE_AFTER", &cfg.RunnerOfflineAfter},
		{"PDM_JOB_LEASE_DURATION", &cfg.JobLeaseDuration},
	} {
		if value, ok := envString(lookup, entry.env); ok {
			parsed, err := time.ParseDuration(value)
			if err != nil {
				return fmt.Errorf("%s must be a valid duration", entry.env)
			}
			*entry.target = parsed
		}
	}
	if value, ok := envString(lookup, "PDM_STALE_JOB_POLICY"); ok {
		cfg.StaleJobPolicy = value
	}
	for _, entry := range []struct {
		env    string
		target *bool
	}{
		{"PDM_WEBHOOK_ALLOW_HTTP", &cfg.WebhookAllowHTTP},
		{"PDM_WEBHOOK_ALLOW_PRIVATE_TARGETS", &cfg.WebhookAllowPrivateTargets},
		{"PDM_SMTP_ALLOW_INSECURE", &cfg.SMTPAllowInsecure},
	} {
		if value, ok := envString(lookup, entry.env); ok {
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return fmt.Errorf("%s must be a boolean", entry.env)
			}
			*entry.target = parsed
		}
	}
	if value, ok := envString(lookup, "PDM_WEBHOOK_MAX_REDIRECTS"); ok {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return errors.New("PDM_WEBHOOK_MAX_REDIRECTS must be an integer")
		}
		cfg.WebhookMaxRedirects = parsed
	}
	if value, ok := envString(lookup, "PDM_SMTP_CA_FILE"); ok {
		cfg.SMTPCAFile = value
	}
	if value, ok := envString(lookup, "PDM_SMTP_TIMEOUT"); ok {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return errors.New("PDM_SMTP_TIMEOUT must be a valid duration")
		}
		cfg.SMTPTimeout = parsed
	}
	for _, entry := range []struct {
		env    string
		target *string
	}{
		{"PDM_SMTP_HOST", &cfg.SMTPHost},
		{"PDM_SMTP_FROM", &cfg.SMTPFrom},
		{"PDM_SMTP_USERNAME", &cfg.SMTPUsername},
		{"PDM_SMTP_PASSWORD_FILE", &cfg.SMTPPasswordFile},
	} {
		if value, ok := envString(lookup, entry.env); ok {
			*entry.target = value
		}
	}
	if value, ok := envString(lookup, "PDM_SMTP_PORT"); ok {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return errors.New("PDM_SMTP_PORT must be an integer")
		}
		cfg.SMTPPort = parsed
	}
	return nil
}

func applySecretEnv(lookup func(string) (string, bool), tokenEnv, fileEnv string, token *string, tokenFile *string) error {
	tokenValue, tokenSet := envString(lookup, tokenEnv)
	fileValue, fileSet := envString(lookup, fileEnv)
	if tokenSet && fileSet {
		return fmt.Errorf("%s and %s cannot both be set", tokenEnv, fileEnv)
	}
	if tokenSet {
		*token = tokenValue
		*tokenFile = ""
	}
	if fileSet {
		*token = ""
		*tokenFile = fileValue
	}
	return nil
}

func applyFlagOverrides(cfg *Config, flagCfg Config, visited map[string]bool, corsRaw string) error {
	setString := func(name string, dest *string, value string) {
		if visited[name] {
			*dest = strings.TrimSpace(value)
		}
	}
	setString("addr", &cfg.Addr, flagCfg.Addr)
	setString("data-dir", &cfg.DataDir, flagCfg.DataDir)
	setString("backup-dir", &cfg.BackupDir, flagCfg.BackupDir)
	setString("deployment-mode", &cfg.DeploymentMode, flagCfg.DeploymentMode)
	setString("presign-key-file", &cfg.PresignKeyFile, flagCfg.PresignKeyFile)
	setString("notification-key-file", &cfg.NotificationKeyFile, flagCfg.NotificationKeyFile)
	if visited["bootstrap-token"] || visited["bootstrap-token-file"] {
		if visited["bootstrap-token"] && visited["bootstrap-token-file"] {
			return errors.New("--bootstrap-token and --bootstrap-token-file cannot both be set")
		}
		cfg.BootstrapToken = ""
		cfg.BootstrapTokenFile = ""
		if visited["bootstrap-token"] {
			cfg.BootstrapToken = flagCfg.BootstrapToken
		} else {
			cfg.BootstrapTokenFile = strings.TrimSpace(flagCfg.BootstrapTokenFile)
		}
	}
	if visited["runner-token"] || visited["runner-token-file"] {
		if visited["runner-token"] && visited["runner-token-file"] {
			return errors.New("--runner-token and --runner-token-file cannot both be set")
		}
		cfg.RunnerToken = ""
		cfg.RunnerTokenFile = ""
		if visited["runner-token"] {
			cfg.RunnerToken = flagCfg.RunnerToken
		} else {
			cfg.RunnerTokenFile = strings.TrimSpace(flagCfg.RunnerTokenFile)
		}
	}
	for _, entry := range []struct {
		name   string
		target *time.Duration
		value  time.Duration
	}{
		{"read-header-timeout", &cfg.ReadHeaderTimeout, flagCfg.ReadHeaderTimeout},
		{"read-timeout", &cfg.ReadTimeout, flagCfg.ReadTimeout},
		{"write-timeout", &cfg.WriteTimeout, flagCfg.WriteTimeout},
		{"idle-timeout", &cfg.IdleTimeout, flagCfg.IdleTimeout},
		{"shutdown-timeout", &cfg.ShutdownTimeout, flagCfg.ShutdownTimeout},
	} {
		if visited[entry.name] {
			*entry.target = entry.value
		}
	}
	if visited["max-request-body-bytes"] {
		cfg.MaxRequestBodyBytes = flagCfg.MaxRequestBodyBytes
	}
	if visited["rate-limit-per-minute"] {
		cfg.RateLimitPerMinute = flagCfg.RateLimitPerMinute
	}
	if visited["rate-limit-burst"] {
		cfg.RateLimitBurst = flagCfg.RateLimitBurst
	}
	if visited["cors-allowed-origins"] {
		cfg.CORSAllowedOrigins = splitOrigins(corsRaw)
	}
	setString("object-store", &cfg.ObjectStoreBackend, flagCfg.ObjectStoreBackend)
	setString("s3-endpoint", &cfg.S3Endpoint, flagCfg.S3Endpoint)
	setString("s3-bucket", &cfg.S3Bucket, flagCfg.S3Bucket)
	setString("s3-region", &cfg.S3Region, flagCfg.S3Region)
	setString("s3-access-key-id", &cfg.S3AccessKeyID, flagCfg.S3AccessKeyID)
	if visited["s3-secret-access-key"] || visited["s3-secret-access-key-file"] {
		if visited["s3-secret-access-key"] && visited["s3-secret-access-key-file"] {
			return errors.New("--s3-secret-access-key and --s3-secret-access-key-file cannot both be set")
		}
		cfg.S3SecretAccessKey = ""
		cfg.S3SecretAccessKeyFile = ""
		if visited["s3-secret-access-key"] {
			cfg.S3SecretAccessKey = flagCfg.S3SecretAccessKey
		} else {
			cfg.S3SecretAccessKeyFile = strings.TrimSpace(flagCfg.S3SecretAccessKeyFile)
		}
	}
	if visited["s3-session-token"] || visited["s3-session-token-file"] {
		if visited["s3-session-token"] && visited["s3-session-token-file"] {
			return errors.New("--s3-session-token and --s3-session-token-file cannot both be set")
		}
		cfg.S3SessionToken = ""
		cfg.S3SessionTokenFile = ""
		if visited["s3-session-token"] {
			cfg.S3SessionToken = flagCfg.S3SessionToken
		} else {
			cfg.S3SessionTokenFile = strings.TrimSpace(flagCfg.S3SessionTokenFile)
		}
	}
	if visited["s3-path-style"] {
		cfg.S3PathStyle = flagCfg.S3PathStyle
	}
	if visited["s3-use-tls"] {
		cfg.S3UseTLS = flagCfg.S3UseTLS
	}
	if visited["s3-timeout"] {
		cfg.S3Timeout = flagCfg.S3Timeout
	}
	if visited["s3-retries"] {
		cfg.S3Retries = flagCfg.S3Retries
	}
	if visited["s3-presign-ttl"] {
		cfg.S3PresignTTL = flagCfg.S3PresignTTL
	}
	if visited["runner-legacy-token-enabled"] {
		cfg.RunnerLegacyTokenEnabled = flagCfg.RunnerLegacyTokenEnabled
	}
	if visited["runner-stale-after"] {
		cfg.RunnerStaleAfter = flagCfg.RunnerStaleAfter
	}
	if visited["runner-offline-after"] {
		cfg.RunnerOfflineAfter = flagCfg.RunnerOfflineAfter
	}
	if visited["job-lease-duration"] {
		cfg.JobLeaseDuration = flagCfg.JobLeaseDuration
	}
	if visited["stale-job-policy"] {
		cfg.StaleJobPolicy = flagCfg.StaleJobPolicy
	}
	if visited["webhook-allow-http"] {
		cfg.WebhookAllowHTTP = flagCfg.WebhookAllowHTTP
	}
	if visited["webhook-allow-private-targets"] {
		cfg.WebhookAllowPrivateTargets = flagCfg.WebhookAllowPrivateTargets
	}
	if visited["webhook-max-redirects"] {
		cfg.WebhookMaxRedirects = flagCfg.WebhookMaxRedirects
	}
	if visited["smtp-allow-insecure"] {
		cfg.SMTPAllowInsecure = flagCfg.SMTPAllowInsecure
	}
	if visited["smtp-ca-file"] {
		cfg.SMTPCAFile = strings.TrimSpace(flagCfg.SMTPCAFile)
	}
	if visited["smtp-timeout"] {
		cfg.SMTPTimeout = flagCfg.SMTPTimeout
	}
	setString("smtp-host", &cfg.SMTPHost, flagCfg.SMTPHost)
	if visited["smtp-port"] {
		cfg.SMTPPort = flagCfg.SMTPPort
	}
	setString("smtp-from", &cfg.SMTPFrom, flagCfg.SMTPFrom)
	setString("smtp-username", &cfg.SMTPUsername, flagCfg.SMTPUsername)
	setString("smtp-password-file", &cfg.SMTPPasswordFile, flagCfg.SMTPPasswordFile)
	return nil
}

func splitOrigins(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			origins = append(origins, trimmed)
		}
	}
	return origins
}

func validateBackupDirOutsideDataDir(dataDir, backupDir string) error {
	dataAbs, err := filepath.Abs(dataDir)
	if err != nil {
		return errors.New("data-dir could not be resolved")
	}
	backupAbs, err := filepath.Abs(backupDir)
	if err != nil {
		return errors.New("backup-dir could not be resolved")
	}
	dataAbs = filepath.Clean(dataAbs)
	backupAbs = filepath.Clean(backupAbs)
	if resolved, err := filepath.EvalSymlinks(dataAbs); err == nil {
		dataAbs = filepath.Clean(resolved)
	}
	if resolved, err := filepath.EvalSymlinks(backupAbs); err == nil {
		backupAbs = filepath.Clean(resolved)
	}
	if dataAbs == backupAbs ||
		strings.HasPrefix(backupAbs, dataAbs+string(filepath.Separator)) ||
		strings.HasPrefix(dataAbs, backupAbs+string(filepath.Separator)) {
		return errors.New("backup-dir must be outside data-dir")
	}
	return nil
}

func resolveConfig(cfg *Config) error {
	cfg.Addr = strings.TrimSpace(cfg.Addr)
	cfg.DataDir = strings.TrimSpace(cfg.DataDir)
	cfg.DeploymentMode = strings.ToLower(strings.TrimSpace(cfg.DeploymentMode))
	if cfg.Addr == "" {
		return errors.New("addr must not be empty")
	}
	if cfg.DataDir == "" {
		return errors.New("data-dir must not be empty")
	}
	cfg.BackupDir = strings.TrimSpace(cfg.BackupDir)
	if cfg.BackupDir != "" {
		if err := validateBackupDirOutsideDataDir(cfg.DataDir, cfg.BackupDir); err != nil {
			return err
		}
	}
	if cfg.DeploymentMode == "" {
		cfg.DeploymentMode = DefaultDeploymentMode
	}
	if cfg.DeploymentMode != "single-node" {
		return errors.New("deployment-mode must be single-node (multi-instance/HA is not supported)")
	}
	if cfg.BootstrapToken != "" && cfg.BootstrapTokenFile != "" {
		return errors.New("configure either bootstrap-token or bootstrap-token-file, not both")
	}
	if cfg.RunnerToken != "" && cfg.RunnerTokenFile != "" {
		return errors.New("configure either runner-token or runner-token-file, not both")
	}
	if cfg.BootstrapTokenFile != "" {
		token, err := readSecretFile(cfg.BootstrapTokenFile, "bootstrap-token-file")
		if err != nil {
			return err
		}
		cfg.BootstrapToken = token
	}
	if cfg.RunnerTokenFile != "" {
		token, err := readSecretFile(cfg.RunnerTokenFile, "runner-token-file")
		if err != nil {
			return err
		}
		cfg.RunnerToken = token
	}
	if strings.TrimSpace(cfg.RunnerToken) == "" && cfg.RunnerLegacyTokenEnabled {
		return errors.New("runner-token or runner-token-file must not be empty when runner-legacy-token-enabled is true")
	}
	if strings.TrimSpace(cfg.PresignKeyFile) == "" {
		cfg.PresignKeyFile = filepath.Join(cfg.DataDir, "presign.key")
	}
	if strings.TrimSpace(cfg.NotificationKeyFile) == "" {
		cfg.NotificationKeyFile = filepath.Join(cfg.DataDir, "notification.key")
	}
	if cfg.ReadHeaderTimeout <= 0 {
		return errors.New("read-header-timeout must be positive")
	}
	if cfg.ReadTimeout <= 0 {
		return errors.New("read-timeout must be positive")
	}
	if cfg.WriteTimeout < 0 {
		return errors.New("write-timeout must be zero or positive")
	}
	if cfg.IdleTimeout <= 0 {
		return errors.New("idle-timeout must be positive")
	}
	if cfg.ShutdownTimeout <= 0 {
		return errors.New("shutdown-timeout must be positive")
	}
	if cfg.MaxRequestBodyBytes <= 0 || cfg.MaxRequestBodyBytes > MaxRequestBodyBytesLimit {
		return fmt.Errorf("max-request-body-bytes must be between 1 and %d", MaxRequestBodyBytesLimit)
	}
	if cfg.RateLimitPerMinute < 0 || cfg.RateLimitBurst < 0 {
		return errors.New("rate-limit-per-minute and rate-limit-burst must be non-negative")
	}
	if cfg.RateLimitPerMinute > 0 && cfg.RateLimitBurst <= 0 {
		return errors.New("rate-limit-burst must be positive when rate limiting is enabled")
	}
	normalizedOrigins := make([]string, 0, len(cfg.CORSAllowedOrigins))
	seenOrigins := map[string]struct{}{}
	for _, raw := range cfg.CORSAllowedOrigins {
		origin := strings.TrimSpace(raw)
		if origin == "" {
			continue
		}
		if origin == "*" {
			if _, exists := seenOrigins["*"]; exists {
				continue
			}
			seenOrigins["*"] = struct{}{}
			normalizedOrigins = append(normalizedOrigins, "*")
			continue
		}
		parsed, err := url.Parse(origin)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
			parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("invalid CORS origin: %s", origin)
		}
		normalized := parsed.Scheme + "://" + parsed.Host
		if _, exists := seenOrigins[normalized]; exists {
			continue
		}
		seenOrigins[normalized] = struct{}{}
		normalizedOrigins = append(normalizedOrigins, normalized)
	}
	cfg.CORSAllowedOrigins = normalizedOrigins
	cfg.ObjectStoreBackend = strings.ToLower(strings.TrimSpace(cfg.ObjectStoreBackend))
	if cfg.ObjectStoreBackend == "" {
		cfg.ObjectStoreBackend = DefaultObjectStoreBackend
	}
	switch cfg.ObjectStoreBackend {
	case "local":
	case "s3":
		cfg.S3Endpoint = strings.TrimSpace(cfg.S3Endpoint)
		cfg.S3Bucket = strings.TrimSpace(cfg.S3Bucket)
		cfg.S3Region = strings.TrimSpace(cfg.S3Region)
		if cfg.S3Region == "" {
			cfg.S3Region = DefaultS3Region
		}
		cfg.S3AccessKeyID = strings.TrimSpace(cfg.S3AccessKeyID)
		if cfg.S3Endpoint == "" {
			return errors.New("s3-endpoint is required when object-store is s3")
		}
		if cfg.S3Bucket == "" {
			return errors.New("s3-bucket is required when object-store is s3")
		}
		if cfg.S3AccessKeyID == "" {
			return errors.New("s3-access-key-id is required when object-store is s3")
		}
		if cfg.S3SecretAccessKey != "" && cfg.S3SecretAccessKeyFile != "" {
			return errors.New("configure either s3-secret-access-key or s3-secret-access-key-file, not both")
		}
		if cfg.S3SecretAccessKeyFile != "" {
			secret, err := readSecretFile(cfg.S3SecretAccessKeyFile, "s3-secret-access-key-file")
			if err != nil {
				return err
			}
			cfg.S3SecretAccessKey = secret
		}
		if strings.TrimSpace(cfg.S3SecretAccessKey) == "" {
			return errors.New("s3-secret-access-key or s3-secret-access-key-file must not be empty")
		}
		if cfg.S3SessionToken != "" && cfg.S3SessionTokenFile != "" {
			return errors.New("configure either s3-session-token or s3-session-token-file, not both")
		}
		if cfg.S3SessionTokenFile != "" {
			token, err := readSecretFile(cfg.S3SessionTokenFile, "s3-session-token-file")
			if err != nil {
				return err
			}
			cfg.S3SessionToken = token
		}
		endpoint := cfg.S3Endpoint
		if !strings.Contains(endpoint, "://") {
			scheme := "https"
			if !cfg.S3UseTLS {
				scheme = "http"
			}
			endpoint = scheme + "://" + endpoint
		}
		parsed, err := url.Parse(endpoint)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
			parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
			return errors.New("s3-endpoint must be an http(s) URL or host:port without path/query")
		}
		cfg.S3UseTLS = parsed.Scheme == "https"
		cfg.S3Endpoint = parsed.Scheme + "://" + parsed.Host
		if cfg.S3Timeout <= 0 {
			return errors.New("s3-timeout must be positive")
		}
		if cfg.S3Retries < 0 {
			return errors.New("s3-retries must be non-negative")
		}
		if cfg.S3PresignTTL <= 0 || cfg.S3PresignTTL > S3PresignTTLLimit {
			return errors.New("s3-presign-ttl must be positive and no more than 7 days")
		}
		if !s3BucketNameValid(cfg.S3Bucket) {
			return errors.New("s3-bucket is invalid")
		}
	default:
		return errors.New("object-store must be local or s3")
	}
	cfg.StaleJobPolicy = strings.ToLower(strings.TrimSpace(cfg.StaleJobPolicy))
	if cfg.StaleJobPolicy == "" {
		cfg.StaleJobPolicy = DefaultStaleJobPolicy
	}
	if cfg.StaleJobPolicy != "requeue" && cfg.StaleJobPolicy != "fail" {
		return errors.New("stale-job-policy must be requeue or fail")
	}
	if cfg.RunnerStaleAfter <= 0 {
		return errors.New("runner-stale-after must be positive")
	}
	if cfg.RunnerOfflineAfter <= 0 {
		return errors.New("runner-offline-after must be positive")
	}
	if cfg.RunnerOfflineAfter < cfg.RunnerStaleAfter {
		return errors.New("runner-offline-after must be >= runner-stale-after")
	}
	if cfg.JobLeaseDuration <= 0 {
		return errors.New("job-lease-duration must be positive")
	}
	if cfg.WebhookMaxRedirects < 0 || cfg.WebhookMaxRedirects > 5 {
		return errors.New("webhook-max-redirects must be between 0 and 5")
	}
	if cfg.SMTPTimeout <= 0 {
		return errors.New("smtp-timeout must be positive")
	}
	cfg.SMTPCAFile = strings.TrimSpace(cfg.SMTPCAFile)
	cfg.SMTPHost = strings.TrimSpace(cfg.SMTPHost)
	cfg.SMTPFrom = strings.TrimSpace(cfg.SMTPFrom)
	cfg.SMTPUsername = strings.TrimSpace(cfg.SMTPUsername)
	cfg.SMTPPasswordFile = strings.TrimSpace(cfg.SMTPPasswordFile)
	cfg.SMTPPassword = ""
	if cfg.SMTPHost != "" {
		if strings.ContainsAny(cfg.SMTPHost, " 	\r\n") {
			return errors.New("smtp-host must be a hostname without whitespace")
		}
		if cfg.SMTPPort < 1 || cfg.SMTPPort > 65535 {
			return errors.New("smtp-port must be between 1 and 65535")
		}
		if cfg.SMTPFrom == "" || strings.ContainsAny(cfg.SMTPFrom, " 	\r\n") || !strings.Contains(cfg.SMTPFrom, "@") {
			return errors.New("smtp-from must be a valid email address")
		}
		if cfg.SMTPUsername != "" && cfg.SMTPPasswordFile == "" {
			return errors.New("smtp-password-file is required when smtp-username is set")
		}
		if cfg.SMTPUsername == "" && cfg.SMTPPasswordFile != "" {
			return errors.New("smtp-username is required when smtp-password-file is set")
		}
		if cfg.SMTPPasswordFile != "" {
			password, err := readSecretFile(cfg.SMTPPasswordFile, "smtp-password-file")
			if err != nil {
				return err
			}
			cfg.SMTPPassword = password
		}
	}
	return nil
}

func s3BucketNameValid(bucket string) bool {
	if len(bucket) == 0 || len(bucket) > 63 {
		return false
	}
	for i, char := range bucket {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '.' || char == '-' || char == '_' {
			continue
		}
		if i == 0 && char >= 'A' && char <= 'Z' {
			continue
		}
		return false
	}
	return !strings.Contains(bucket, "..") && !strings.HasPrefix(bucket, ".") && !strings.HasSuffix(bucket, ".")
}

func readSecretFile(path, name string) (string, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s could not be read", name)
	}
	if info.Size() > maxSecretFileBytes {
		return "", fmt.Errorf("%s exceeds maximum secret size", name)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s could not be read", name)
	}
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsAny(token, "\x00\r\n") {
		return "", fmt.Errorf("%s must contain a single non-empty token", name)
	}
	return token, nil
}
