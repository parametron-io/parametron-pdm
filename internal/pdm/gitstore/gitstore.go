// Package gitstore initializes and locates bare Git repositories on local disk.
// Bare repositories never live in object storage.
package gitstore

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// InitBare initializes a bare Git repository at <gitRoot>/<repoID>.git with the
// given default branch and returns the repository path. The repository has no
// worktree.
func InitBare(ctx context.Context, gitRoot string, repoID int64, defaultBranch string) (string, error) {
	if strings.TrimSpace(gitRoot) == "" {
		return "", fmt.Errorf("git root must not be empty")
	}
	if repoID <= 0 {
		return "", fmt.Errorf("repository id must be positive")
	}
	if err := validateBranch(defaultBranch); err != nil {
		return "", err
	}

	path := filepath.Join(gitRoot, fmt.Sprintf("%d.git", repoID))
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("bare repository already exists: %s", path)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat bare repository path: %w", err)
	}

	if err := os.MkdirAll(gitRoot, 0o755); err != nil {
		return "", fmt.Errorf("create git root: %w", err)
	}

	command := exec.CommandContext(ctx, "git", "init", "--bare", "--initial-branch="+defaultBranch, path)
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	output, err := command.CombinedOutput()
	if err != nil {
		_ = os.RemoveAll(path)
		return "", fmt.Errorf("git init --bare: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return path, nil
}

func validateBranch(branch string) error {
	if branch == "" || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	if strings.Contains(branch, "..") || strings.ContainsAny(branch, " \t\r\n~^:?*[\\") {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	return nil
}
