package gitstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// CaptureRefsDirect reads all refs of a bare repository from packed-refs and
// loose ref files without spawning Git. Callers coordinate with ref mutations
// through refbarrier.Lock so the captured list is a consistent point-in-time
// snapshot and stays cheap with many repositories.
func CaptureRefsDirect(ctx context.Context, repoDir string) ([]GitRef, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := os.Stat(repoDir)
	if err != nil {
		return nil, fmt.Errorf("inspect bare repository %s: %w", repoDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("bare repository path is not a directory: %s", repoDir)
	}
	refs := map[string]string{}
	packedPath := filepath.Join(repoDir, "packed-refs")
	if content, readErr := os.ReadFile(packedPath); readErr == nil {
		for _, rawLine := range strings.Split(string(content), "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
				continue
			}
			parts := strings.SplitN(line, " ", 2)
			if len(parts) != 2 || !gitObjectIDPattern.MatchString(parts[0]) || !strings.HasPrefix(parts[1], "refs/") {
				return nil, fmt.Errorf("malformed packed-refs line %q", line)
			}
			refs[parts[1]] = parts[0]
		}
	} else if !os.IsNotExist(readErr) {
		return nil, fmt.Errorf("read packed-refs: %w", readErr)
	}
	refsRoot := filepath.Join(repoDir, "refs")
	if refsInfo, statErr := os.Lstat(refsRoot); statErr == nil {
		if refsInfo.Mode()&os.ModeSymlink != 0 || !refsInfo.IsDir() {
			return nil, fmt.Errorf("repository refs path is unsafe")
		}
		walkErr := filepath.WalkDir(refsRoot, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
				return fmt.Errorf("repository ref is not a regular file: %s", path)
			}
			relative, err := filepath.Rel(repoDir, path)
			if err != nil {
				return err
			}
			name := filepath.ToSlash(relative)
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value := strings.TrimSpace(string(content))
			if strings.HasPrefix(value, "ref: ") {
				resolved, ok := resolveLooseRef(refsRoot, strings.TrimSpace(strings.TrimPrefix(value, "ref: ")), 0)
				if !ok {
					return fmt.Errorf("unresolvable symbolic ref %s", name)
				}
				value = resolved
			}
			if !strings.HasPrefix(name, "refs/") || !gitObjectIDPattern.MatchString(value) {
				return fmt.Errorf("malformed loose ref %s", name)
			}
			refs[name] = value
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}
	} else if !os.IsNotExist(statErr) {
		return nil, fmt.Errorf("inspect repository refs: %w", statErr)
	}
	list := make([]GitRef, 0, len(refs))
	for name, object := range refs {
		list = append(list, GitRef{Name: name, Object: object})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

// TreeFilesAtObject returns the files in the commit tree resolved from a
// captured Git object id (tag objects are peeled to commits). It does not look
// up a live ref, so later ref changes cannot alter the captured tree.
func TreeFilesAtObject(ctx context.Context, repoDir, object string) ([]TreeFile, error) {
	if !gitObjectIDPattern.MatchString(object) {
		return nil, fmt.Errorf("invalid object id %q", object)
	}
	result, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "--quiet", object+"^{commit}")
	if err != nil {
		if result.exitCode == 1 {
			return []TreeFile{}, nil
		}
		return nil, err
	}
	commit := strings.TrimSpace(string(result.stdout))
	if !gitObjectIDPattern.MatchString(commit) {
		return nil, fmt.Errorf("unexpected commit id %q for object %s", commit, object)
	}
	return ListTreeFiles(ctx, repoDir, commit)
}

func resolveLooseRef(refsRoot, refName string, depth int) (string, bool) {
	if depth > 4 || !strings.HasPrefix(refName, "refs/") || strings.Contains(refName, "..") {
		return "", false
	}
	content, err := os.ReadFile(filepath.Join(refsRoot, filepath.FromSlash(strings.TrimPrefix(refName, "refs/"))))
	if err != nil {
		return "", false
	}
	value := strings.TrimSpace(string(content))
	if strings.HasPrefix(value, "ref: ") {
		return resolveLooseRef(refsRoot, strings.TrimSpace(strings.TrimPrefix(value, "ref: ")), depth+1)
	}
	if !gitObjectIDPattern.MatchString(value) {
		return "", false
	}
	return value, true
}
