package gitstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ReachableObjectSize returns the total content size in bytes of all Git
// objects reachable from refs (commits, trees, and blobs). Multiple refs share
// each object once; unreachable objects and bare repository metadata are not
// counted.
func ReachableObjectSize(ctx context.Context, repoDir string) (int64, error) {
	if strings.TrimSpace(repoDir) == "" {
		return 0, fmt.Errorf("repository directory is required")
	}
	if _, err := os.Stat(filepath.Clean(repoDir)); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("stat repository directory: %w", err)
	}
	listed, err := runGit(ctx, repoDir, nil, nil, "rev-list", "--objects", "--all")
	if err != nil {
		return 0, err
	}
	seen := map[string]struct{}{}
	ids := make([]string, 0)
	for _, line := range strings.Split(string(listed.stdout), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		oid := fields[0]
		if !gitObjectIDPattern.MatchString(oid) {
			continue
		}
		if _, ok := seen[oid]; ok {
			continue
		}
		seen[oid] = struct{}{}
		ids = append(ids, oid)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	input := strings.Join(ids, "\n") + "\n"
	checked, err := runGit(ctx, repoDir, nil, []byte(input), "cat-file", "--batch-check=%(objectsize)")
	if err != nil {
		return 0, err
	}
	var total int64
	for _, line := range strings.Split(strings.TrimSpace(string(checked.stdout)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		size, err := strconv.ParseInt(line, 10, 64)
		if err != nil || size < 0 {
			return 0, fmt.Errorf("parse git object size %q", line)
		}
		total += size
	}
	return total, nil
}
