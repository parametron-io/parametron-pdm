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

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/refbarrier"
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
	return initBareAtPath(ctx, filepath.Join(gitRoot, fmt.Sprintf("%d.git", repoID)), gitRoot, defaultBranch)
}

// InitBareAt initializes a bare Git repository at an explicit path with the
// given default branch and returns that path.
func InitBareAt(ctx context.Context, path, defaultBranch string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("repository path must not be empty")
	}
	if err := validateBranch(defaultBranch); err != nil {
		return "", err
	}
	return initBareAtPath(ctx, path, filepath.Dir(path), defaultBranch)
}

func initBareAtPath(ctx context.Context, path, parentDir, defaultBranch string) (string, error) {
	release := refbarrier.RLock(filepath.Clean(parentDir))
	defer release()
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("bare repository already exists: %s", path)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat bare repository path: %w", err)
	}

	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return "", fmt.Errorf("create git root: %w", err)
	}

	command := exec.CommandContext(ctx, "git", "init", "--bare", "--initial-branch="+defaultBranch, path)
	command.Env = gitNoGCEnv()
	output, err := command.CombinedOutput()
	if err != nil {
		_ = os.RemoveAll(path)
		return "", fmt.Errorf("git init --bare: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if _, err := runGit(ctx, path, nil, nil, "config", "gc.auto", "0"); err != nil {
		_ = os.RemoveAll(path)
		return "", fmt.Errorf("configure git no-gc: %w", err)
	}
	if _, err := runGit(ctx, path, nil, nil, "config", "maintenance.auto", "false"); err != nil {
		_ = os.RemoveAll(path)
		return "", fmt.Errorf("configure git no-maintenance: %w", err)
	}
	return path, nil
}

func validateBranch(branch string) error {
	return model.ValidateBranchName(branch)
}
