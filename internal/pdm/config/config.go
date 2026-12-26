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

	// BootstrapUsername and BootstrapEmail define the fixed Phase 1 bootstrap
	// identity. The bootstrap identity is created idempotently at server start.
	BootstrapUsername = "admin"
	BootstrapEmail    = "admin@parametron.local"

	maxSecretFileBytes = 8192
)

// Config holds the PDM server startup configuration.
type Config struct {
	ConfigFile          string
	Addr                string
	DataDir             string
	DeploymentMode      string
	BootstrapToken      string
	BootstrapTokenFile  string
	RunnerToken         string
	RunnerTokenFile     string
	PresignKeyFile      string
	NotificationKeyFile string
	ReadHeaderTimeout   time.Duration
	ReadTimeout         time.Duration
	WriteTimeout        time.Duration
	IdleTimeout         time.Duration
	ShutdownTimeout     time.Duration
	MaxRequestBodyBytes int64
	RateLimitPerMinute  int
	RateLimitBurst      int
	CORSAllowedOrigins  []string
	Help                bool
}

type fileConfig struct {
	Addr                *string  `yaml:"addr"`
	DataDir             *string  `yaml:"data_dir"`
	DeploymentMode      *string  `yaml:"deployment_mode"`
	BootstrapToken      *string  `yaml:"bootstrap_token"`
	BootstrapTokenFile  *string  `yaml:"bootstrap_token_file"`
	RunnerToken         *string  `yaml:"runner_token"`
	RunnerTokenFile     *string  `yaml:"runner_token_file"`
	PresignKeyFile      *string  `yaml:"presign_key_file"`
	NotificationKeyFile *string  `yaml:"notification_key_file"`
	ReadHeaderTimeout   *string  `yaml:"read_header_timeout"`
	ReadTimeout         *string  `yaml:"read_timeout"`
	WriteTimeout        *string  `yaml:"write_timeout"`
	IdleTimeout         *string  `yaml:"idle_timeout"`
	ShutdownTimeout     *string  `yaml:"shutdown_timeout"`
	MaxRequestBodyBytes *int64   `yaml:"max_request_body_bytes"`
	RateLimitPerMinute  *int     `yaml:"rate_limit_per_minute"`
	RateLimitBurst      *int     `yaml:"rate_limit_burst"`
	CORSAllowedOrigins  []string `yaml:"cors_allowed_origins"`
}

func defaultConfig() Config {
	return Config{
		Addr:                DefaultAddr,
		DataDir:             DefaultDataDir,
		DeploymentMode:      DefaultDeploymentMode,
		ReadHeaderTimeout:   DefaultReadHeaderTimeout,
		ReadTimeout:         DefaultReadTimeout,
		WriteTimeout:        DefaultWriteTimeout,
		IdleTimeout:         DefaultIdleTimeout,
		ShutdownTimeout:     DefaultShutdownTimeout,
		MaxRequestBodyBytes: DefaultMaxRequestBodyBytes,
		RateLimitPerMinute:  DefaultRateLimitPerMinute,
		RateLimitBurst:      DefaultRateLimitBurst,
		CORSAllowedOrigins:  []string{},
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
	if strings.TrimSpace(cfg.BootstrapToken) == "" {
		return errors.New("bootstrap-token or bootstrap-token-file must not be empty")
	}
	if strings.TrimSpace(cfg.RunnerToken) == "" {
		return errors.New("runner-token or runner-token-file must not be empty")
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
	return nil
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
