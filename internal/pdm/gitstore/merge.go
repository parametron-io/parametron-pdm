package gitstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// MergeBase returns the merge-base commit of a and b, or an empty string when
// the commits have no common ancestor.
func MergeBase(ctx context.Context, repoDir, a, b string) (string, error) {
	if !gitObjectIDPattern.MatchString(a) || !gitObjectIDPattern.MatchString(b) {
		return "", fmt.Errorf("invalid commit id")
	}
	result, err := runGit(ctx, repoDir, nil, nil, "merge-base", a, b)
	if err != nil {
		if result.exitCode == 1 && strings.TrimSpace(string(result.stdout)) == "" {
			return "", nil
		}
		return "", err
	}
	commit := strings.TrimSpace(string(result.stdout))
	if commit == "" {
		return "", nil
	}
	if !gitObjectIDPattern.MatchString(commit) {
		return "", fmt.Errorf("unexpected merge-base object id %q", commit)
	}
	return commit, nil
}

// MergeText performs a real three-way text merge with git merge-file. The
// returned conflict flag is true when the merge could not be applied cleanly.
func MergeText(ctx context.Context, base, ours, theirs []byte) ([]byte, bool, error) {
	dir, err := os.MkdirTemp("", "parametron-pdm-merge-*")
	if err != nil {
		return nil, false, fmt.Errorf("create merge temp directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	basePath := filepath.Join(dir, "base")
	oursPath := filepath.Join(dir, "ours")
	theirsPath := filepath.Join(dir, "theirs")
	if err := os.WriteFile(basePath, base, 0o600); err != nil {
		return nil, false, err
	}
	if err := os.WriteFile(oursPath, ours, 0o600); err != nil {
		return nil, false, err
	}
	if err := os.WriteFile(theirsPath, theirs, 0o600); err != nil {
		return nil, false, err
	}
	command := exec.CommandContext(ctx, "git", "merge-file", "-p", oursPath, basePath, theirsPath)
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	runErr := command.Run()
	if runErr == nil {
		return stdout.Bytes(), false, nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		code := exitErr.ExitCode()
		if code > 0 && code < 128 {
			return stdout.Bytes(), true, nil
		}
	}
	return nil, false, fmt.Errorf("git merge-file: %w: %s", runErr, strings.TrimSpace(stderr.String()))
}
