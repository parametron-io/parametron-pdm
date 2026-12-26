package keyring

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"strings"
	"time"
)

// RunCLI implements local key rotation:
//
//	parametron-pdm key rotate --kind notification|presign --key-file PATH
//	parametron-pdm key rotate --notification-key-file PATH
//	parametron-pdm key rotate --presign-key-file PATH
func RunCLI(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return invalidKeyCommand("key subcommand is required (rotate)")
	}
	if args[0] != "rotate" {
		return invalidKeyCommand("unknown key subcommand: " + args[0])
	}
	flags := flag.NewFlagSet("parametron-pdm key rotate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	kind := flags.String("kind", "", "Key kind: notification or presign (with --key-file)")
	keyFile := flags.String("key-file", "", "Key file path (with --kind)")
	notificationKeyFile := flags.String("notification-key-file", "", "Rotate this notification key file")
	presignKeyFile := flags.String("presign-key-file", "", "Rotate this presign key file")
	if err := flags.Parse(args[1:]); err != nil {
		return invalidKeyCommand("invalid key rotate arguments")
	}
	if flags.NArg() > 0 {
		return invalidKeyCommand("unexpected arguments")
	}
	targets := make([]struct {
		kind string
		path string
	}, 0, 2)
	if strings.TrimSpace(*notificationKeyFile) != "" {
		targets = append(targets, struct{ kind, path string }{kind: "notification", path: strings.TrimSpace(*notificationKeyFile)})
	}
	if strings.TrimSpace(*presignKeyFile) != "" {
		targets = append(targets, struct{ kind, path string }{kind: "presign", path: strings.TrimSpace(*presignKeyFile)})
	}
	if strings.TrimSpace(*kind) != "" || strings.TrimSpace(*keyFile) != "" {
		if len(targets) > 0 {
			return invalidKeyCommand("use either --kind/--key-file or --notification-key-file/--presign-key-file")
		}
		targetKind := strings.ToLower(strings.TrimSpace(*kind))
		if (targetKind != "notification" && targetKind != "presign") || strings.TrimSpace(*keyFile) == "" {
			return invalidKeyCommand("--kind must be notification or presign and --key-file is required")
		}
		targets = append(targets, struct{ kind, path string }{kind: targetKind, path: strings.TrimSpace(*keyFile)})
	}
	if len(targets) != 1 {
		return invalidKeyCommand("exactly one key rotation target is required")
	}
	_ = ctx
	now := time.Now().UTC()
	result, err := RotateFile(targets[0].path, now, targets[0].kind)
	if err != nil {
		return &KeyError{Code: "key_rotation_failed", Message: "key rotation failed", Err: err}
	}
	data, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return &KeyError{Code: "key_rotation_failed", Message: "encode rotation result failed", Err: err}
	}
	_, err = stdout.Write(append(data, '\n'))
	return err
}

// KeyError is a stable CLI error envelope.
type KeyError struct {
	Code    string
	Message string
	Err     error
}

func (e *KeyError) Error() string {
	if e.Err != nil && e.Err.Error() != "" {
		return e.Code + ": " + e.Message + ": " + e.Err.Error()
	}
	return e.Code + ": " + e.Message
}

func (e *KeyError) Unwrap() error { return e.Err }

func invalidKeyCommand(message string) error {
	return &KeyError{Code: "invalid_request", Message: message}
}
