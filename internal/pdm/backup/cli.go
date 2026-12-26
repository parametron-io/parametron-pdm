package backup

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/objstore"
)

func writeCLIResult(stdout io.Writer, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

// RunCLI implements the operator CLI:
//
//	parametron-pdm backup create --data-dir DIR --out BACKUP_DIR
//	parametron-pdm backup verify --backup BACKUP_DIR
//	parametron-pdm backup restore --backup BACKUP_DIR --data-dir DIR [--force]
//	parametron-pdm restore --backup BACKUP_DIR --data-dir DIR [--force]
func RunCLI(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return backupError("invalid_request", "backup or restore subcommand is required", nil)
	}
	switch args[0] {
	case "restore":
		return runRestoreCLI(ctx, args[1:], stdout, stderr)
	case "backup":
		if len(args) < 2 {
			return backupError("invalid_request", "backup requires create, verify, or restore", nil)
		}
		switch args[1] {
		case "create":
			return runCreateCLI(ctx, args[2:], stdout, stderr)
		case "verify":
			return runVerifyCLI(ctx, args[2:], stdout, stderr)
		case "restore":
			return runRestoreCLI(ctx, args[2:], stdout, stderr)
		default:
			return backupError("invalid_request", "unknown backup subcommand: "+args[1], nil)
		}
	default:
		return backupError("invalid_request", "unknown command: "+args[0], nil)
	}
}

func newCLIFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	flags := flag.NewFlagSet("parametron-pdm "+name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	return flags
}

type objectStoreCLIFlags struct {
	backend          *string
	endpoint         *string
	bucket           *string
	region           *string
	accessKeyID      *string
	secretKey        *string
	secretKeyFile    *string
	sessionToken     *string
	sessionTokenFile *string
	pathStyle        *bool
	useTLS           *bool
	timeout          *time.Duration
	retries          *int
	envErr           error
}

func envDefault(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return strings.TrimSpace(value)
	}
	return fallback
}

func addObjectStoreCLIFlags(flags *flag.FlagSet) *objectStoreCLIFlags {
	opts := &objectStoreCLIFlags{}
	opts.backend = flags.String("object-store", envDefault("PDM_OBJECT_STORE", "local"), "Object storage backend for backup/restore (local|s3)")
	opts.endpoint = flags.String("s3-endpoint", envDefault("PDM_S3_ENDPOINT", ""), "S3-compatible endpoint URL or host:port")
	opts.bucket = flags.String("s3-bucket", envDefault("PDM_S3_BUCKET", ""), "S3-compatible bucket name")
	opts.region = flags.String("s3-region", envDefault("PDM_S3_REGION", "us-east-1"), "S3-compatible signing region")
	opts.accessKeyID = flags.String("s3-access-key-id", envDefault("PDM_S3_ACCESS_KEY_ID", ""), "S3 access key id")
	opts.secretKey = flags.String("s3-secret-access-key", envDefault("PDM_S3_SECRET_ACCESS_KEY", ""), "S3 secret access key (prefer secret file)")
	opts.secretKeyFile = flags.String("s3-secret-access-key-file", envDefault("PDM_S3_SECRET_ACCESS_KEY_FILE", ""), "File containing the S3 secret access key")
	opts.sessionToken = flags.String("s3-session-token", envDefault("PDM_S3_SESSION_TOKEN", ""), "S3 session token (prefer secret file)")
	opts.sessionTokenFile = flags.String("s3-session-token-file", envDefault("PDM_S3_SESSION_TOKEN_FILE", ""), "File containing the S3 session token")
	pathStyleDefault := true
	if raw := envDefault("PDM_S3_PATH_STYLE", ""); raw != "" {
		if parsed, err := parseBool(raw); err == nil {
			pathStyleDefault = parsed
		} else if opts.envErr == nil {
			opts.envErr = errors.New("invalid PDM_S3_PATH_STYLE")
		}
	}
	useTLSDefault := true
	if raw := envDefault("PDM_S3_USE_TLS", ""); raw != "" {
		if parsed, err := parseBool(raw); err == nil {
			useTLSDefault = parsed
		} else if opts.envErr == nil {
			opts.envErr = errors.New("invalid PDM_S3_USE_TLS")
		}
	}
	timeoutDefault := 30 * time.Second
	if raw := envDefault("PDM_S3_TIMEOUT", ""); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil {
			timeoutDefault = parsed
		} else if opts.envErr == nil {
			opts.envErr = errors.New("invalid PDM_S3_TIMEOUT")
		}
	}
	retriesDefault := 3
	if raw := envDefault("PDM_S3_RETRIES", ""); raw != "" {
		if parsed, err := parsePositiveInt(raw); err == nil {
			retriesDefault = parsed
		} else if opts.envErr == nil {
			opts.envErr = errors.New("invalid PDM_S3_RETRIES")
		}
	}
	opts.pathStyle = flags.Bool("s3-path-style", pathStyleDefault, "Use path-style S3 addressing")
	opts.useTLS = flags.Bool("s3-use-tls", useTLSDefault, "Use TLS when S3 endpoint has no scheme")
	opts.timeout = flags.Duration("s3-timeout", timeoutDefault, "S3 per-request timeout")
	opts.retries = flags.Int("s3-retries", retriesDefault, "S3 retry attempts for transient failures")
	return opts
}

func parseBool(raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, errors.New("invalid boolean")
	}
}

func parsePositiveInt(raw string) (int, error) {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value < 0 {
		return 0, errors.New("invalid integer")
	}
	return value, nil
}

func readCLISecretFile(path, name string) (string, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", backupError("invalid_request", name+" could not be read", map[string]any{})
	}
	if info.Size() > 8192 {
		return "", backupError("invalid_request", name+" exceeds maximum secret size", map[string]any{})
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", backupError("invalid_request", name+" could not be read", map[string]any{})
	}
	token := strings.TrimSpace(string(data))
	if token == "" || strings.ContainsAny(token, "\x00\r\n") {
		return "", backupError("invalid_request", name+" must contain a single non-empty token", map[string]any{})
	}
	return token, nil
}

func (opts *objectStoreCLIFlags) resolve(flags *flag.FlagSet) (objstore.Store, func(string) objstore.Store, error) {
	visited := map[string]bool{}
	flags.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	backend := strings.ToLower(strings.TrimSpace(*opts.backend))
	if backend == "" || backend == "local" {
		return nil, nil, nil
	}
	if backend != "s3" {
		return nil, nil, backupError("invalid_request", "object-store must be local or s3", map[string]any{})
	}
	if opts.envErr != nil {
		return nil, nil, backupError("invalid_request", opts.envErr.Error(), map[string]any{})
	}
	secret := strings.TrimSpace(*opts.secretKey)
	secretFile := strings.TrimSpace(*opts.secretKeyFile)
	if visited["s3-secret-access-key"] || visited["s3-secret-access-key-file"] {
		if visited["s3-secret-access-key"] && visited["s3-secret-access-key-file"] {
			return nil, nil, backupError("invalid_request", "s3 secret key and secret key file cannot both be set", map[string]any{})
		}
		if visited["s3-secret-access-key"] {
			secretFile = ""
		} else {
			secret = ""
		}
	}
	if secret != "" && secretFile != "" {
		return nil, nil, backupError("invalid_request", "s3 secret key and secret key file cannot both be set", map[string]any{})
	}
	if secretFile != "" {
		value, err := readCLISecretFile(secretFile, "s3-secret-access-key-file")
		if err != nil {
			return nil, nil, err
		}
		secret = value
	}
	session := strings.TrimSpace(*opts.sessionToken)
	sessionFile := strings.TrimSpace(*opts.sessionTokenFile)
	if visited["s3-session-token"] || visited["s3-session-token-file"] {
		if visited["s3-session-token"] && visited["s3-session-token-file"] {
			return nil, nil, backupError("invalid_request", "s3 session token and session token file cannot both be set", map[string]any{})
		}
		if visited["s3-session-token"] {
			sessionFile = ""
		} else {
			session = ""
		}
	}
	if session != "" && sessionFile != "" {
		return nil, nil, backupError("invalid_request", "s3 session token and session token file cannot both be set", map[string]any{})
	}
	if sessionFile != "" {
		value, err := readCLISecretFile(sessionFile, "s3-session-token-file")
		if err != nil {
			return nil, nil, err
		}
		session = value
	}
	store, err := objstore.NewS3(objstore.S3Config{
		Endpoint: strings.TrimSpace(*opts.endpoint), Bucket: strings.TrimSpace(*opts.bucket),
		Region: strings.TrimSpace(*opts.region), AccessKeyID: strings.TrimSpace(*opts.accessKeyID),
		SecretAccessKey: secret, SessionToken: session,
		PathStyle: *opts.pathStyle, UseTLS: *opts.useTLS, Timeout: *opts.timeout, Retries: *opts.retries,
	})
	if err != nil {
		return nil, nil, backupError("invalid_request", "s3 object store configuration is invalid", map[string]any{})
	}
	factory := func(string) objstore.Store { return store }
	return store, factory, nil
}

func runCreateCLI(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := newCLIFlagSet("backup create", stderr)
	dataDir := flags.String("data-dir", "", "PDM data directory (required)")
	out := flags.String("out", "", "backup destination directory (required)")
	objectFlags := addObjectStoreCLIFlags(flags)
	if err := flags.Parse(args); err != nil {
		return backupError("invalid_request", "invalid backup create arguments", nil)
	}
	if flags.NArg() > 0 {
		return backupError("invalid_request", "unexpected arguments", nil)
	}
	if strings.TrimSpace(*dataDir) == "" || strings.TrimSpace(*out) == "" {
		return backupError("invalid_request", "--data-dir and --out are required", nil)
	}
	objects, _, err := objectFlags.resolve(flags)
	if err != nil {
		return err
	}
	result, err := Create(ctx, CreateOptions{DataDir: *dataDir, BackupDir: *out, Objects: objects})
	if err != nil {
		return err
	}
	return writeCLIResult(stdout, result)
}

func runVerifyCLI(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := newCLIFlagSet("backup verify", stderr)
	backupDir := flags.String("backup", "", "backup directory (required)")
	if err := flags.Parse(args); err != nil {
		return backupError("invalid_request", "invalid backup verify arguments", nil)
	}
	if flags.NArg() > 0 {
		return backupError("invalid_request", "unexpected arguments", nil)
	}
	if strings.TrimSpace(*backupDir) == "" {
		return backupError("invalid_request", "--backup is required", nil)
	}
	result, err := Verify(ctx, VerifyOptions{BackupDir: *backupDir})
	if err != nil {
		return err
	}
	return writeCLIResult(stdout, result)
}

func runRestoreCLI(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := newCLIFlagSet("restore", stderr)
	backupDir := flags.String("backup", "", "backup directory (required)")
	dataDir := flags.String("data-dir", "", "target data directory (required)")
	force := flags.Bool("force", false, "explicitly replace a non-empty target data directory")
	objectFlags := addObjectStoreCLIFlags(flags)
	if err := flags.Parse(args); err != nil {
		return backupError("invalid_request", "invalid restore arguments", nil)
	}
	if flags.NArg() > 0 {
		return backupError("invalid_request", "unexpected arguments", nil)
	}
	if strings.TrimSpace(*backupDir) == "" || strings.TrimSpace(*dataDir) == "" {
		return backupError("invalid_request", "--backup and --data-dir are required", nil)
	}
	_, factory, err := objectFlags.resolve(flags)
	if err != nil {
		return err
	}
	result, err := Restore(ctx, RestoreOptions{BackupDir: *backupDir, DataDir: *dataDir, Force: *force, ObjectStore: factory})
	if err != nil {
		return err
	}
	return writeCLIResult(stdout, result)
}
