package gitstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// RepositoryDiskUsage returns Git's reported disk usage for objects reachable
// from all refs using `git rev-list --disk-usage --objects --all`. A missing
// local repository directory reports zero bytes.
func RepositoryDiskUsage(ctx context.Context, repoDir string) (int64, error) {
	if strings.TrimSpace(repoDir) == "" {
		return 0, fmt.Errorf("repository directory is required")
	}
	if _, err := os.Stat(filepath.Clean(repoDir)); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("stat repository directory: %w", err)
	}
	result, err := runGit(ctx, repoDir, nil, nil, "rev-list", "--disk-usage", "--objects", "--all")
	if err != nil {
		return 0, err
	}
	text := strings.TrimSpace(string(result.stdout))
	if text == "" {
		return 0, nil
	}
	size, err := strconv.ParseInt(text, 10, 64)
	if err != nil || size < 0 {
		return 0, fmt.Errorf("parse git disk usage %q", text)
	}
	return size, nil
}
