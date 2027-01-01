package gitstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var tagObjectPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// CloneBare creates an independent bare Git repository at <gitRoot>/<repoID>.git
// by copying all refs/objects from sourceDir. The target has no origin remote
// and does not depend on the source path after creation.
func CloneBare(ctx context.Context, gitRoot string, repoID int64, sourceDir string) (string, error) {
	if strings.TrimSpace(gitRoot) == "" || repoID <= 0 || strings.TrimSpace(sourceDir) == "" {
		return "", fmt.Errorf("invalid clone arguments")
	}
	release := lockGitRootRefs(gitRoot)
	defer release()
	sourceInfo, err := os.Stat(sourceDir)
	if err != nil || !sourceInfo.IsDir() {
		return "", fmt.Errorf("source bare repository not found: %s", sourceDir)
	}
	target := filepath.Join(gitRoot, fmt.Sprintf("%d.git", repoID))
	if _, err := os.Stat(target); err == nil {
		return "", fmt.Errorf("bare repository already exists: %s", target)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat target bare repository: %w", err)
	}
	if err := os.MkdirAll(gitRoot, 0o755); err != nil {
		return "", fmt.Errorf("create git root: %w", err)
	}
	command := exec.CommandContext(ctx, "git", "clone", "--bare", "--no-hardlinks", sourceDir, target)
	command.Env = gitNoGCEnv()
	output, err := command.CombinedOutput()
	if err != nil {
		_ = os.RemoveAll(target)
		return "", fmt.Errorf("git clone --bare: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if _, err := runGit(ctx, target, nil, nil, "config", "gc.auto", "0"); err != nil {
		_ = os.RemoveAll(target)
		return "", fmt.Errorf("configure cloned git no-gc: %w", err)
	}
	if _, err := runGit(ctx, target, nil, nil, "config", "maintenance.auto", "false"); err != nil {
		_ = os.RemoveAll(target)
		return "", fmt.Errorf("configure cloned git no-maintenance: %w", err)
	}
	_ = runRemoveRemote(ctx, target, "origin")
	return target, nil
}

func runRemoveRemote(ctx context.Context, repoDir, remote string) error {
	_, err := runGit(ctx, repoDir, nil, nil, "remote", "remove", remote)
	return err
}

// FetchBranch fetches refs/heads/<branch> from a local bare/source repository
// into repoDir and returns the fetched commit object id.
func FetchBranch(ctx context.Context, repoDir, sourceDir, branch string) (string, error) {
	if err := validateBranch(branch); err != nil {
		return "", err
	}
	if strings.TrimSpace(sourceDir) == "" {
		return "", fmt.Errorf("source repository path is required")
	}
	release := lockRepoRefs(repoDir)
	defer release()
	if _, err := runGit(ctx, repoDir, nil, nil, "fetch", "--no-tags", "--force", sourceDir, "refs/heads/"+branch); err != nil {
		return "", err
	}
	result, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "FETCH_HEAD")
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(result.stdout))
	if !gitObjectIDPattern.MatchString(commit) {
		return "", fmt.Errorf("unexpected fetched commit id %q", commit)
	}
	return commit, nil
}

// CommitsBetween returns commits reachable from head but not from base in
// oldest-first deterministic order.
func CommitsBetween(ctx context.Context, repoDir, base, head string) ([]string, error) {
	if !gitObjectIDPattern.MatchString(base) || !gitObjectIDPattern.MatchString(head) {
		return nil, fmt.Errorf("invalid commit id")
	}
	result, err := runGit(ctx, repoDir, nil, nil, "rev-list", "--reverse", base+".."+head)
	if err != nil {
		return nil, err
	}
	commits := make([]string, 0)
	for _, line := range strings.Split(string(result.stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !gitObjectIDPattern.MatchString(line) {
			return nil, fmt.Errorf("unexpected commit id %q", line)
		}
		commits = append(commits, line)
	}
	return commits, nil
}

// ResolveTag returns the commit pointed at by refs/tags/<name> when present.
func ResolveTag(ctx context.Context, repoDir, name string) (string, bool, error) {
	if err := validateTagName(name); err != nil {
		return "", false, err
	}
	result, err := runGit(ctx, repoDir, nil, nil, "rev-parse", "--verify", "--quiet", "refs/tags/"+name+"^{commit}")
	if err != nil {
		if result.exitCode == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	commit := strings.TrimSpace(string(result.stdout))
	if !gitObjectIDPattern.MatchString(commit) {
		return "", false, fmt.Errorf("unexpected tag commit id %q", commit)
	}
	return commit, true, nil
}

// CreateTag creates refs/tags/<name> at commit with compare-and-swap expected
// old value (empty means tag must not exist).
func CreateTag(ctx context.Context, repoDir, name, commit, expectedOld string) error {
	if err := validateTagName(name); err != nil {
		return err
	}
	if !gitObjectIDPattern.MatchString(commit) {
		return fmt.Errorf("invalid tag target commit id %q", commit)
	}
	expected := expectedOld
	if expected == "" {
		expected = strings.Repeat("0", 40)
	} else if !gitObjectIDPattern.MatchString(expected) {
		return fmt.Errorf("invalid expected tag object id %q", expectedOld)
	}
	release := lockRepoRefs(repoDir)
	defer release()
	_, err := runGit(ctx, repoDir, nil, nil, "update-ref", "refs/tags/"+name, commit, expected)
	return err
}

// DeleteTagCAS deletes refs/tags/<name> when it still points at expectedCommit.
func DeleteTagCAS(ctx context.Context, repoDir, name, expectedCommit string) error {
	if err := validateTagName(name); err != nil {
		return err
	}
	if !gitObjectIDPattern.MatchString(expectedCommit) {
		return fmt.Errorf("invalid expected tag commit id %q", expectedCommit)
	}
	release := lockRepoRefs(repoDir)
	defer release()
	_, err := runGit(ctx, repoDir, nil, nil, "update-ref", "-d", "refs/tags/"+name, expectedCommit)
	return err
}

func validateTagName(name string) error {
	if strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) || len(name) > 200 {
		return errors.New("invalid tag name")
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.Contains(name, "//") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") || strings.HasSuffix(name, ".") {
		return errors.New("invalid tag name")
	}
	if !tagObjectPattern.MatchString(name) {
		return errors.New("invalid tag name")
	}
	return nil
}

// GitRef is one deterministic Git ref and target object id.
type GitRef struct {
	Name   string `json:"name"`
	Object string `json:"object"`
}

// ListRefs returns all Git refs ordered by refname.
func ListRefs(ctx context.Context, repoDir string) ([]GitRef, error) {
	result, err := runGit(ctx, repoDir, nil, nil, "for-each-ref", "--format=%(refname)%00%(objectname)")
	if err != nil {
		return nil, err
	}
	refs := make([]GitRef, 0)
	for _, line := range strings.Split(string(result.stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 2)
		if len(parts) != 2 || !strings.HasPrefix(parts[0], "refs/") || !gitObjectIDPattern.MatchString(parts[1]) {
			return nil, fmt.Errorf("unexpected git ref output %q", line)
		}
		refs = append(refs, GitRef{Name: parts[0], Object: parts[1]})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	return refs, nil
}

// FSCK runs full Git object/ref integrity checking on a bare repository.
func FSCK(ctx context.Context, repoDir string) error {
	if _, err := runGit(ctx, repoDir, nil, nil, "fsck", "--full", "--no-progress"); err != nil {
		return err
	}
	return nil
}
