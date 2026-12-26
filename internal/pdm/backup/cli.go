package backup

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"strings"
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

func runCreateCLI(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	flags := newCLIFlagSet("backup create", stderr)
	dataDir := flags.String("data-dir", "", "PDM data directory (required)")
	out := flags.String("out", "", "backup destination directory (required)")
	if err := flags.Parse(args); err != nil {
		return backupError("invalid_request", "invalid backup create arguments", nil)
	}
	if flags.NArg() > 0 {
		return backupError("invalid_request", "unexpected arguments", nil)
	}
	if strings.TrimSpace(*dataDir) == "" || strings.TrimSpace(*out) == "" {
		return backupError("invalid_request", "--data-dir and --out are required", nil)
	}
	result, err := Create(ctx, CreateOptions{DataDir: *dataDir, BackupDir: *out})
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
	if err := flags.Parse(args); err != nil {
		return backupError("invalid_request", "invalid restore arguments", nil)
	}
	if flags.NArg() > 0 {
		return backupError("invalid_request", "unexpected arguments", nil)
	}
	if strings.TrimSpace(*backupDir) == "" || strings.TrimSpace(*dataDir) == "" {
		return backupError("invalid_request", "--backup and --data-dir are required", nil)
	}
	result, err := Restore(ctx, RestoreOptions{BackupDir: *backupDir, DataDir: *dataDir, Force: *force})
	if err != nil {
		return err
	}
	return writeCLIResult(stdout, result)
}
