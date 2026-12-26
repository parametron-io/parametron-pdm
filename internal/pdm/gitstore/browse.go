package gitstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrCommitNotFound reports a missing commit object.
var ErrCommitNotFound = errors.New("git commit not found")

// ErrPathNotFound reports a path that is not a blob in the commit tree.
var ErrPathNotFound = errors.New("git path not found")

// CommitMetadata is deterministic read-only commit metadata.
type CommitMetadata struct {
	SHA            string   `json:"sha"`
	TreeSHA        string   `json:"tree_sha"`
	Parents        []string `json:"parents"`
	AuthorName     string   `json:"author_name"`
	AuthorEmail    string   `json:"author_email"`
	CommitterName  string   `json:"committer_name"`
	CommitterEmail string   `json:"committer_email"`
	AuthoredAt     string   `json:"authored_at"`
	CommittedAt    string   `json:"committed_at"`
	Subject        string   `json:"subject"`
	Message        string   `json:"message"`
}

// CommitFileMetadata is metadata for one blob file in a commit tree.
type CommitFileMetadata struct {
	Path      string
	SHA256    string
	SizeBytes int64
	Binary    bool
}

// CommitFileChange is one changed path between two commits (base may be empty
// for a root commit). Old/New are nil when the path did not exist on that side.
type CommitFileChange struct {
	Path       string
	ChangeType string
	Old        *CommitFileMetadata
	New        *CommitFileMetadata
	Binary     bool
}

// ValidCommitID reports whether value is a full SHA-1/SHA-256 Git commit id.
func ValidCommitID(value string) bool {
	return gitObjectIDPattern.MatchString(value)
}

var browsePathArgsPattern = regexp.MustCompile(`^[^\x00-\x1f\x7f\\]+$`)

func validateBrowsePath(path string) error {
	if path == "" || strings.ContainsAny(path, "\x00\r\n\\") {
		return ErrPathNotFound
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return ErrPathNotFound
		}
	}
	if !browsePathArgsPattern.MatchString(path) {
		return ErrPathNotFound
	}
	return nil
}

// commitFormat matches parseCommitRecord fields: H,T,P,an,ae,at,cn,ce,ct,s,B.
const commitFormat = `%H%x1f%T%x1f%P%x1f%an%x1f%ae%x1f%at%x1f%cn%x1f%ce%x1f%ct%x1f%s%x1f%B%x1e`

func parseCommitRecords(output string) ([]CommitMetadata, error) {
	commits := make([]CommitMetadata, 0)
	for _, raw := range strings.Split(output, "\x1e") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		meta, err := parseCommitRecord(raw)
		if err != nil {
			return nil, err
		}
		commits = append(commits, meta)
	}
	return commits, nil
}

func parseCommitRecord(record string) (CommitMetadata, error) {
	fields := strings.SplitN(record, "\x1f", 11)
	if len(fields) != 11 {
		return CommitMetadata{}, fmt.Errorf("malformed commit metadata record")
	}
	parents := []string{}
	if strings.TrimSpace(fields[2]) != "" {
		parents = strings.Fields(fields[2])
	}
	parseUnix := func(value string) (string, error) {
		seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			return "", fmt.Errorf("invalid commit timestamp %q: %w", value, err)
		}
		return time.Unix(seconds, 0).UTC().Format(time.RFC3339), nil
	}
	authoredAt, err := parseUnix(fields[5])
	if err != nil {
		return CommitMetadata{}, err
	}
	committedAt, err := parseUnix(fields[8])
	if err != nil {
		return CommitMetadata{}, err
	}
	return CommitMetadata{
		SHA: fields[0], TreeSHA: fields[1], Parents: parents,
		AuthorName: fields[3], AuthorEmail: fields[4], AuthoredAt: authoredAt,
		CommitterName: fields[6], CommitterEmail: fields[7], CommittedAt: committedAt,
		Subject: fields[9], Message: strings.TrimRight(fields[10], "\n"),
	}, nil
}

// GetCommit returns metadata for one commit id.
func GetCommit(ctx context.Context, repoDir, commit string) (CommitMetadata, error) {
	if !gitObjectIDPattern.MatchString(commit) {
		return CommitMetadata{}, fmt.Errorf("invalid commit id %q", commit)
	}
	result, err := runGit(ctx, repoDir, nil, nil, "show", "-s", "--no-show-signature", "--format="+commitFormat, commit)
	if err != nil {
		if result.exitCode != 0 {
			return CommitMetadata{}, ErrCommitNotFound
		}
		return CommitMetadata{}, err
	}
	commits, err := parseCommitRecords(string(result.stdout))
	if err != nil || len(commits) != 1 {
		if err == nil {
			err = fmt.Errorf("unexpected commit metadata record count %d", len(commits))
		}
		return CommitMetadata{}, err
	}
	return commits[0], nil
}

// ListCommits returns commits reachable from start newest-first in Git
// deterministic topo order with skip/limit pagination and total count.
func ListCommits(ctx context.Context, repoDir, start string, limit, offset int) ([]CommitMetadata, int, error) {
	if start == "" {
		return []CommitMetadata{}, 0, nil
	}
	if !gitObjectIDPattern.MatchString(start) {
		return nil, 0, fmt.Errorf("invalid commit id %q", start)
	}
	exists, err := CommitExists(ctx, repoDir, start)
	if err != nil {
		return nil, 0, err
	}
	if !exists {
		return nil, 0, ErrCommitNotFound
	}
	countResult, err := runGit(ctx, repoDir, nil, nil, "rev-list", "--count", start)
	if err != nil {
		return nil, 0, err
	}
	total, err := strconv.Atoi(strings.TrimSpace(string(countResult.stdout)))
	if err != nil {
		return nil, 0, fmt.Errorf("parse commit count: %w", err)
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	if total == 0 || offset >= total {
		return []CommitMetadata{}, total, nil
	}
	result, err := runGit(ctx, repoDir, nil, nil,
		"log", "--topo-order", "--no-show-signature",
		"--skip="+strconv.Itoa(offset), "-n", strconv.Itoa(limit),
		"--format="+commitFormat, start)
	if err != nil {
		return nil, 0, err
	}
	commits, err := parseCommitRecords(string(result.stdout))
	if err != nil {
		return nil, 0, err
	}
	if commits == nil {
		commits = []CommitMetadata{}
	}
	return commits, total, nil
}

func lsTreeEntryAtCommit(ctx context.Context, repoDir, commit, path string) (string, error) {
	if !gitObjectIDPattern.MatchString(commit) {
		return "", fmt.Errorf("invalid commit id %q", commit)
	}
	if err := validateBrowsePath(path); err != nil {
		return "", err
	}
	if !browsePathArgsPattern.MatchString(path) {
		return "", ErrPathNotFound
	}
	result, err := runGit(ctx, repoDir, nil, nil, "ls-tree", "-z", commit, "--", ":(literal)"+path)
	if err != nil {
		return "", err
	}
	for _, record := range bytes.Split(result.stdout, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		meta, pathBytes, ok := bytes.Cut(record, []byte{'\t'})
		if !ok {
			return "", fmt.Errorf("malformed ls-tree record")
		}
		fields := strings.Fields(string(meta))
		if len(fields) < 3 {
			return "", fmt.Errorf("malformed ls-tree metadata")
		}
		if string(pathBytes) != path {
			continue
		}
		if fields[1] != "blob" {
			return "", ErrPathNotFound
		}
		return fields[2], nil
	}
	return "", ErrPathNotFound
}

func metadataFromBlob(path string, blob []byte) CommitFileMetadata {
	if digest, size, ok := parseLFSContent(blob); ok {
		return CommitFileMetadata{Path: path, SHA256: digest, SizeBytes: size, Binary: true}
	}
	digest, size := treeFileContentIdentity(blob)
	return CommitFileMetadata{Path: path, SHA256: digest, SizeBytes: size, Binary: isBinaryContent(blob)}
}

// FileMetadataAtCommit returns file metadata from the commit tree. Binary
// files stored as LFS-style pointers report their object digest/size and
// Binary=true; directories/missing paths return ErrPathNotFound.
func FileMetadataAtCommit(ctx context.Context, repoDir, commit, path string) (CommitFileMetadata, error) {
	oid, err := lsTreeEntryAtCommit(ctx, repoDir, commit, path)
	if err != nil {
		return CommitFileMetadata{}, err
	}
	result, err := runGit(ctx, repoDir, nil, nil, "cat-file", "blob", oid)
	if err != nil {
		return CommitFileMetadata{}, err
	}
	return metadataFromBlob(path, result.stdout), nil
}

func diffTreeStatuses(ctx context.Context, repoDir, base, commit string) ([][2]string, error) {
	if !gitObjectIDPattern.MatchString(commit) {
		return nil, fmt.Errorf("invalid commit id %q", commit)
	}
	if base != "" {
		if !gitObjectIDPattern.MatchString(base) {
			return nil, fmt.Errorf("invalid base commit id %q", base)
		}
	}
	args := []string{"diff-tree", "--no-commit-id", "--name-status", "-r", "-z", "--no-renames"}
	if base == "" {
		args = append(args, "--root", commit)
	} else {
		args = append(args, base, commit)
	}
	result, err := runGit(ctx, repoDir, nil, nil, args...)
	if err != nil {
		return nil, err
	}
	records := bytes.Split(result.stdout, []byte{0})
	changes := make([][2]string, 0)
	for i := 0; i+1 < len(records); i += 2 {
		status := strings.TrimSpace(string(records[i]))
		path := string(records[i+1])
		if status == "" && path == "" {
			continue
		}
		if status == "" || path == "" || len(status) != 1 {
			return nil, fmt.Errorf("malformed diff-tree record")
		}
		changes = append(changes, [2]string{status, path})
	}
	return changes, nil
}

// ListCommitFileChanges lists changed paths between base and commit with
// old/new metadata and binary detection. Empty base compares a root commit
// against an empty tree. Results are sorted by path ascending.
func ListCommitFileChanges(ctx context.Context, repoDir, base, commit string) ([]CommitFileChange, error) {
	if commit == "" {
		return nil, fmt.Errorf("commit id is required")
	}
	statuses, err := diffTreeStatuses(ctx, repoDir, base, commit)
	if err != nil {
		return nil, err
	}
	changes := make([]CommitFileChange, 0, len(statuses))
	for _, entry := range statuses {
		status, path := entry[0], entry[1]
		var oldMeta, newMeta *CommitFileMetadata
		if base != "" {
			meta, err := FileMetadataAtCommit(ctx, repoDir, base, path)
			if err == nil {
				copyMeta := meta
				oldMeta = &copyMeta
			} else if !errors.Is(err, ErrPathNotFound) {
				return nil, err
			}
		}
		meta, err := FileMetadataAtCommit(ctx, repoDir, commit, path)
		if err == nil {
			copyMeta := meta
			newMeta = &copyMeta
		} else if !errors.Is(err, ErrPathNotFound) {
			return nil, err
		}
		changeType := "modified"
		switch status {
		case "A":
			changeType = "added"
		case "D":
			changeType = "deleted"
		case "M", "T":
			changeType = "modified"
		default:
			changeType = "modified"
		}
		binary := false
		if oldMeta != nil && oldMeta.Binary {
			binary = true
		}
		if newMeta != nil && newMeta.Binary {
			binary = true
		}
		changes = append(changes, CommitFileChange{
			Path: path, ChangeType: changeType, Old: oldMeta, New: newMeta, Binary: binary,
		})
	}
	// diff-tree output is already path-ordered, but sort defensively.
	for i := 1; i < len(changes); i++ {
		for j := i; j > 0 && changes[j].Path < changes[j-1].Path; j-- {
			changes[j], changes[j-1] = changes[j-1], changes[j]
		}
	}
	return changes, nil
}

// CommitFileDiffText returns the unified Git patch for one text file change.
// Callers must only invoke this for non-binary changes.
func CommitFileDiffText(ctx context.Context, repoDir, base, commit, path string) (string, error) {
	if !gitObjectIDPattern.MatchString(commit) {
		return "", fmt.Errorf("invalid commit id %q", commit)
	}
	if base != "" {
		if !gitObjectIDPattern.MatchString(base) {
			return "", fmt.Errorf("invalid base commit id %q", base)
		}
	}
	if err := validateBrowsePath(path); err != nil {
		return "", err
	}
	if !browsePathArgsPattern.MatchString(path) {
		return "", ErrPathNotFound
	}
	args := []string{"diff-tree", "--no-commit-id", "--patch", "--no-color", "--no-ext-diff", "--no-textconv", "--unified=3", "--no-renames"}
	if base == "" {
		args = append(args, "--root", commit, "--", ":(literal)"+path)
	} else {
		args = append(args, base, commit, "--", ":(literal)"+path)
	}
	result, err := runGit(ctx, repoDir, nil, nil, args...)
	if err != nil {
		return "", err
	}
	return string(result.stdout), nil
}
