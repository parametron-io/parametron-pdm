package gitstore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// CommitAuthorName and CommitAuthorEmail are the fixed PDM commit identity.
	CommitAuthorName  = "Parametron PDM"
	CommitAuthorEmail = "pdm@parametron.local"

	lfsPointerVersion = "version https://git-lfs.github.com/spec/v1"
	intentTrailerKey  = "Parametron-Intent: "
)

var (
	gitObjectIDPattern = regexp.MustCompile(`^[0-9a-f]{40}(?:[0-9a-f]{24})?$`)
	digestPattern      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// BarePath returns the deterministic local bare repository path for repoID.
func BarePath(gitRoot string, repoID int64) string {
	return filepath.Join(gitRoot, fmt.Sprintf("%d.git", repoID))
}

// TreeFile is one file in a repository tree with resolved content identity.
type TreeFile struct {
	Path      string
	SHA256    string
	SizeBytes int64
}

type gitResult struct {
	stdout   []byte
	stderr   []byte
	exitCode int
}

func runGit(ctx context.Context, repoDir string, extraEnv []string, stdin []byte, args ...string) (gitResult, error) {
	var reader io.Reader
	if stdin != nil {
		reader = bytes.NewReader(stdin)
	}
	return runGitStream(ctx, repoDir, extraEnv, reader, args...)
}

func runGitStream(ctx context.Context, repoDir string, extraEnv []string, stdin io.Reader, args ...string) (gitResult, error) {
	commandArgs := append([]string{"--git-dir", repoDir}, args...)
	command := exec.CommandContext(ctx, "git", commandArgs...)
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	command.Env = append(command.Env, extraEnv...)
	if stdin != nil {
		command.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	result := gitResult{stdout: stdout.Bytes(), stderr: stderr.Bytes()}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			result.exitCode = exitErr.ExitCode()
		} else {
			result.exitCode = -1
		}
		return result, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return result, nil
}

// Head returns the current commit for branch and whether the branch exists.
var headBranchPattern = regexp.MustCompile(`^[A-Za-z0-9._/@-]+$`)

func Head(ctx context.Context, repoDir, branch string) (string, bool, error) {
	if err := validateBranch(branch); err != nil {
		return "", false, err
	}
	if !headBranchPattern.MatchString(branch) {
		return "", false, fmt.Errorf("invalid branch name")
	}
	result, err := runGit(ctx, repoDir, nil, nil, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch)
	if err != nil {
		return "", false, err
	}
	commit := strings.TrimSpace(string(result.stdout))
	if commit == "" {
		return "", false, nil
	}
	if !gitObjectIDPattern.MatchString(commit) {
		return "", false, fmt.Errorf("unexpected git object id %q", commit)
	}
	return commit, true, nil
}

// CommitExists reports whether commit resolves to an existing commit object.
func CommitExists(ctx context.Context, repoDir, commit string) (bool, error) {
	if !gitObjectIDPattern.MatchString(commit) {
		return false, nil
	}
	_, err := runGit(ctx, repoDir, nil, nil, "cat-file", "-e", commit+"^{commit}")
	if err == nil {
		return true, nil
	}
	return false, nil
}

// IsAncestor reports whether ancestor is an ancestor of descendant.
func IsAncestor(ctx context.Context, repoDir, ancestor, descendant string) (bool, error) {
	if !gitObjectIDPattern.MatchString(ancestor) || !gitObjectIDPattern.MatchString(descendant) {
		return false, fmt.Errorf("invalid commit id")
	}
	result, err := runGit(ctx, repoDir, nil, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if result.exitCode == 1 {
		return false, nil
	}
	return false, err
}

// ChangedPaths returns paths changed between two commits, sorted deterministically.
func ChangedPaths(ctx context.Context, repoDir, from, to string) ([]string, error) {
	if !gitObjectIDPattern.MatchString(from) || !gitObjectIDPattern.MatchString(to) {
		return nil, fmt.Errorf("invalid commit id")
	}
	result, err := runGit(ctx, repoDir, nil, nil, "diff", "--name-only", "-z", from, to)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0)
	for _, raw := range bytes.Split(result.stdout, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		paths = append(paths, string(raw))
	}
	sort.Strings(paths)
	return paths, nil
}

// ListTreePaths returns all file paths in a commit tree, sorted.
func ListTreePaths(ctx context.Context, repoDir, commit string) ([]string, error) {
	if commit == "" {
		return []string{}, nil
	}
	if !gitObjectIDPattern.MatchString(commit) {
		return nil, fmt.Errorf("invalid commit id %q", commit)
	}
	result, err := runGit(ctx, repoDir, nil, nil, "ls-tree", "-r", "-z", "--name-only", commit)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0)
	for _, raw := range bytes.Split(result.stdout, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		paths = append(paths, string(raw))
	}
	sort.Strings(paths)
	return paths, nil
}

// ListTreeFiles returns the files in a commit tree with their content SHA-256
// and size. Binary contents stored as LFS-style pointers resolve to the
// pointer oid/size; text contents are hashed directly.
func ListTreeFiles(ctx context.Context, repoDir, commit string) ([]TreeFile, error) {
	if commit == "" {
		return []TreeFile{}, nil
	}
	if !gitObjectIDPattern.MatchString(commit) {
		return nil, fmt.Errorf("invalid commit id %q", commit)
	}
	result, err := runGit(ctx, repoDir, nil, nil, "ls-tree", "-r", "-z", commit)
	if err != nil {
		return nil, err
	}

	entries := make([]TreeFile, 0)
	for _, record := range bytes.Split(result.stdout, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		meta, pathBytes, ok := bytes.Cut(record, []byte{'\t'})
		if !ok {
			return nil, fmt.Errorf("malformed ls-tree record %q", record)
		}
		fields := strings.Fields(string(meta))
		if len(fields) < 3 || fields[1] != "blob" {
			return nil, fmt.Errorf("unsupported tree entry %q", record)
		}
		digest, size, err := streamTreeFileIdentity(ctx, repoDir, fields[2])
		if err != nil {
			return nil, err
		}
		entries = append(entries, TreeFile{
			Path:      string(pathBytes),
			SHA256:    digest,
			SizeBytes: size,
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, nil
}

func treeFileContentIdentity(blobContent []byte) (string, int64) {
	if digest, size, ok := parseLFSContent(blobContent); ok {
		return digest, size
	}
	sum := sha256.Sum256(blobContent)
	return hex.EncodeToString(sum[:]), int64(len(blobContent))
}

func streamTreeFileIdentity(ctx context.Context, repoDir, oid string) (string, int64, error) {
	command := exec.CommandContext(ctx, "git", "--git-dir", repoDir, "cat-file", "blob", oid)
	command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	stdout, err := command.StdoutPipe()
	if err != nil {
		return "", 0, err
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		return "", 0, err
	}
	waitErr := func() error {
		if err := command.Wait(); err != nil {
			return fmt.Errorf("git cat-file blob %s: %w: %s", oid, err, strings.TrimSpace(stderr.String()))
		}
		return nil
	}
	reader := bufio.NewReaderSize(stdout, 4096)
	head, peekErr := reader.Peek(1024)
	if peekErr != nil && peekErr != io.EOF {
		_ = command.Process.Kill()
		_ = waitErr()
		return "", 0, peekErr
	}
	if len(head) < 1024 {
		content := append([]byte(nil), head...)
		if digest, size, ok := parseLFSContent(content); ok {
			if err := waitErr(); err != nil {
				return "", 0, err
			}
			return digest, size, nil
		}
		sum := sha256.Sum256(content)
		if err := waitErr(); err != nil {
			return "", 0, err
		}
		return hex.EncodeToString(sum[:]), int64(len(content)), nil
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(hasher, reader)
	if copyErr != nil {
		_ = command.Process.Kill()
		_ = waitErr()
		return "", 0, copyErr
	}
	if err := waitErr(); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), written, nil
}

func parseLFSContent(content []byte) (string, int64, bool) {
	text := string(content)
	if !strings.HasPrefix(text, lfsPointerVersion+"\n") {
		return "", 0, false
	}
	lines := strings.Split(text, "\n")
	if len(lines) != 4 || lines[3] != "" {
		return "", 0, false
	}
	if !strings.HasPrefix(lines[1], "oid sha256:") || !strings.HasPrefix(lines[2], "size ") {
		return "", 0, false
	}
	digest := strings.TrimPrefix(lines[1], "oid sha256:")
	if !digestPattern.MatchString(digest) {
		return "", 0, false
	}
	size, err := strconv.ParseInt(strings.TrimPrefix(lines[2], "size "), 10, 64)
	if err != nil || size < 0 {
		return "", 0, false
	}
	return digest, size, true
}

func isBinaryContent(content []byte) bool {
	if bytes.IndexByte(content, 0) >= 0 {
		return true
	}
	return !utf8.Valid(content)
}

// StoredBlobPointer returns the LFS-style pointer stored in Git for binary
// content with the given digest and exact byte size.
func StoredBlobPointer(digest string, sizeBytes int64) []byte {
	pointer := fmt.Sprintf("%s\noid sha256:%s\nsize %d\n", lfsPointerVersion, digest, sizeBytes)
	return []byte(pointer)
}

// StoredBlobContent returns the bytes stored in Git for uploaded content:
// raw content for text files and an LFS-style pointer for binary content.
func StoredBlobContent(content []byte, digest string) []byte {
	if !isBinaryContent(content) {
		return content
	}
	return StoredBlobPointer(digest, int64(len(content)))
}

var (
	ErrContentDigestMismatch = errors.New("streamed content digest mismatch")
)

// ContentStreamInfo is the streaming classification result for one object.
type ContentStreamInfo struct {
	Binary    bool
	SizeBytes int64
	SHA256    string
}

type streamBinaryDetector struct {
	binary     bool
	pending    [utf8.UTFMax]byte
	pendingLen int
}

func (d *streamBinaryDetector) write(p []byte) {
	if d.binary || len(p) == 0 {
		return
	}
	for len(p) > 0 {
		if d.pendingLen > 0 {
			d.pending[d.pendingLen] = p[0]
			d.pendingLen++
			p = p[1:]
			if !utf8.FullRune(d.pending[:d.pendingLen]) {
				if d.pendingLen >= utf8.UTFMax {
					d.binary = true
					return
				}
				continue
			}
			r, size := utf8.DecodeRune(d.pending[:d.pendingLen])
			if r == utf8.RuneError && size == 1 {
				d.binary = true
				return
			}
			d.pendingLen = 0
			continue
		}
		if p[0] < utf8.RuneSelf {
			if p[0] == 0 {
				d.binary = true
				return
			}
			p = p[1:]
			continue
		}
		if !utf8.FullRune(p) {
			d.pendingLen = copy(d.pending[:], p)
			return
		}
		r, size := utf8.DecodeRune(p)
		if r == utf8.RuneError && size == 1 {
			d.binary = true
			return
		}
		p = p[size:]
	}
}

func (d *streamBinaryDetector) isBinary() bool {
	return d.binary || d.pendingLen > 0
}

// ClassifyContentStream streams reader once to determine binary/text exactly
// like isBinaryContent (zero byte or invalid UTF-8 anywhere), total size, and
// SHA-256. It always reads the entire stream even after a zero byte or invalid
// UTF-8 byte so callers can verify the content digest (notably S3 uploads).
func ClassifyContentStream(ctx context.Context, reader io.Reader) (ContentStreamInfo, error) {
	if reader == nil {
		return ContentStreamInfo{}, fmt.Errorf("content reader must not be nil")
	}
	hasher := sha256.New()
	detector := &streamBinaryDetector{}
	buffer := make([]byte, 32*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return ContentStreamInfo{}, err
		}
		n, readErr := reader.Read(buffer)
		if n > 0 {
			total += int64(n)
			_, _ = hasher.Write(buffer[:n])
			detector.write(buffer[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return ContentStreamInfo{}, readErr
		}
	}
	return ContentStreamInfo{
		Binary:    detector.isBinary(),
		SizeBytes: total,
		SHA256:    hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

type contentDigestVerifier struct {
	reader   io.Reader
	hasher   hash.Hash
	expected string
	mismatch bool
}

func (v *contentDigestVerifier) Read(p []byte) (int, error) {
	n, err := v.reader.Read(p)
	if n > 0 {
		_, _ = v.hasher.Write(p[:n])
	}
	if err == io.EOF && hex.EncodeToString(v.hasher.Sum(nil)) != v.expected {
		v.mismatch = true
		return n, ErrContentDigestMismatch
	}
	return n, err
}

// CommitChange describes one tree change for BuildCommit. Content carries
// in-memory bytes for small/synthesized changes; Open, when set, streams the
// change content from object storage instead of keeping it in memory.
type CommitChange struct {
	Path    string
	Action  string
	Content []byte
	SHA256  string
	Open    func(context.Context) (io.ReadCloser, error)
}

// BuildCommitParams carries all inputs for deterministic commit construction.
type BuildCommitParams struct {
	RepoDir        string
	Parent         string
	Parents        []string
	IdempotencyKey string
	Message        string
	AuthorDate     time.Time
	Changes        []CommitChange
	// AuthorName and AuthorEmail override the fixed PDM commit author identity
	// for commits that must attribute a specific user. The committer identity
	// always stays the fixed PDM identity.
	AuthorName  string
	AuthorEmail string
	// OmitIntentTrailer writes Message without the check-in intent trailer.
	OmitIntentTrailer bool
	// StoreBinaryVerbatim stores binary changes as raw blobs instead of
	// LFS-style pointers.
	StoreBinaryVerbatim bool
}

// BuildCommit constructs a deterministic commit from the parent tree and the
// requested changes using Git plumbing in a temporary index. It writes Git
// objects but does not update any branch ref.
func BuildCommit(ctx context.Context, params BuildCommitParams) (commitSHA, treeSHA string, err error) {
	if strings.TrimSpace(params.RepoDir) == "" {
		return "", "", fmt.Errorf("repository directory is required")
	}
	if params.IdempotencyKey == "" || strings.ContainsAny(params.IdempotencyKey, "\r\n") {
		return "", "", fmt.Errorf("idempotency key is required and must not contain newlines")
	}
	if params.Parent != "" && !gitObjectIDPattern.MatchString(params.Parent) {
		return "", "", fmt.Errorf("invalid parent commit id %q", params.Parent)
	}
	parents := make([]string, 0, 2)
	if params.Parent != "" {
		parents = append(parents, params.Parent)
	}
	for _, parent := range params.Parents {
		if !gitObjectIDPattern.MatchString(parent) {
			return "", "", fmt.Errorf("invalid parent commit id %q", parent)
		}
		if len(parents) > 0 && parents[len(parents)-1] == parent {
			continue
		}
		parents = append(parents, parent)
	}

	changes := append([]CommitChange(nil), params.Changes...)
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })

	tempDir, err := os.MkdirTemp("", "parametron-pdm-index-*")
	if err != nil {
		return "", "", fmt.Errorf("create temporary index directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()

	indexFile := filepath.Join(tempDir, "index")
	authorDate := params.AuthorDate.UTC()
	gitDate := "@" + strconv.FormatInt(authorDate.Unix(), 10) + " +0000"
	authorName := CommitAuthorName
	authorEmail := CommitAuthorEmail
	if strings.TrimSpace(params.AuthorName) != "" || strings.TrimSpace(params.AuthorEmail) != "" {
		authorName = sanitizeGitIdent(params.AuthorName)
		authorEmail = sanitizeGitIdent(params.AuthorEmail)
	}
	env := []string{
		"GIT_INDEX_FILE=" + indexFile,
		"GIT_AUTHOR_NAME=" + authorName,
		"GIT_AUTHOR_EMAIL=" + authorEmail,
		"GIT_COMMITTER_NAME=" + CommitAuthorName,
		"GIT_COMMITTER_EMAIL=" + CommitAuthorEmail,
		"GIT_AUTHOR_DATE=" + gitDate,
		"GIT_COMMITTER_DATE=" + gitDate,
	}

	if len(parents) > 0 {
		if _, err := runGit(ctx, params.RepoDir, env, nil, "read-tree", parents[0]); err != nil {
			return "", "", err
		}
	} else {
		if _, err := runGit(ctx, params.RepoDir, env, nil, "read-tree", "--empty"); err != nil {
			return "", "", err
		}
	}

	var indexInfo bytes.Buffer
	for _, change := range changes {
		switch change.Action {
		case "delete":
			fmt.Fprintf(&indexInfo, "0 0000000000000000000000000000000000000000\t%s\n", change.Path)
		case "add", "modify":
			var blobResult gitResult
			var hashErr error
			if change.Open != nil {
				reader, openErr := change.Open(ctx)
				if openErr != nil {
					return "", "", fmt.Errorf("open streamed content for %s: %w", change.Path, openErr)
				}
				verifier := &contentDigestVerifier{reader: reader, hasher: sha256.New(), expected: change.SHA256}
				blobResult, hashErr = runGitStream(ctx, params.RepoDir, env, verifier, "hash-object", "-w", "--stdin")
				_ = reader.Close()
				if verifier.mismatch {
					return "", "", fmt.Errorf("%w for %s", ErrContentDigestMismatch, change.Path)
				}
			} else {
				stored := change.Content
				if !params.StoreBinaryVerbatim {
					stored = StoredBlobContent(change.Content, change.SHA256)
				}
				blobResult, hashErr = runGit(ctx, params.RepoDir, env, stored, "hash-object", "-w", "--stdin")
			}
			if hashErr != nil {
				return "", "", hashErr
			}
			blobSHA := strings.TrimSpace(string(blobResult.stdout))
			if !gitObjectIDPattern.MatchString(blobSHA) {
				return "", "", fmt.Errorf("unexpected blob object id %q", blobSHA)
			}
			fmt.Fprintf(&indexInfo, "100644 %s\t%s\n", blobSHA, change.Path)
		default:
			return "", "", fmt.Errorf("unsupported change action %q", change.Action)
		}
	}
	if _, err := runGit(ctx, params.RepoDir, env, indexInfo.Bytes(), "update-index", "--index-info"); err != nil {
		return "", "", err
	}

	treeResult, err := runGit(ctx, params.RepoDir, env, nil, "write-tree")
	if err != nil {
		return "", "", err
	}
	treeSHA = strings.TrimSpace(string(treeResult.stdout))
	if !gitObjectIDPattern.MatchString(treeSHA) {
		return "", "", fmt.Errorf("unexpected tree object id %q", treeSHA)
	}

	message := fmt.Sprintf("checkin: %s\n\n%s%s\n", params.IdempotencyKey, intentTrailerKey, params.IdempotencyKey)
	if strings.TrimSpace(params.Message) != "" {
		message = strings.TrimRight(params.Message, "\n") + "\n\n" + intentTrailerKey + params.IdempotencyKey + "\n"
	}
	if params.OmitIntentTrailer {
		message = strings.TrimRight(params.Message, "\n") + "\n"
		if strings.TrimSpace(params.Message) == "" {
			message = "Update settings\n"
		}
	}
	commitArgs := []string{"commit-tree", treeSHA}
	for _, parent := range parents {
		commitArgs = append(commitArgs, "-p", parent)
	}
	commitResult, err := runGit(ctx, params.RepoDir, env, []byte(message), commitArgs...)
	if err != nil {
		return "", "", err
	}
	commitSHA = strings.TrimSpace(string(commitResult.stdout))
	if !gitObjectIDPattern.MatchString(commitSHA) {
		return "", "", fmt.Errorf("unexpected commit object id %q", commitSHA)
	}
	return commitSHA, treeSHA, nil
}

func sanitizeGitIdent(value string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '\x00', '\r', '\n':
			return -1
		default:
			return r
		}
	}, value)
}

// FileContentAtCommit returns the raw blob content of path in commit.
func FileContentAtCommit(ctx context.Context, repoDir, commit, path string) ([]byte, error) {
	if !gitObjectIDPattern.MatchString(commit) {
		return nil, fmt.Errorf("invalid commit id %q", commit)
	}
	if err := validateBrowsePath(path); err != nil {
		return nil, err
	}
	result, err := runGit(ctx, repoDir, nil, nil, "cat-file", "blob", commit+":"+path)
	if err != nil {
		if result.exitCode != 0 {
			return nil, ErrPathNotFound
		}
		return nil, err
	}
	return append([]byte(nil), result.stdout...), nil
}

// UpdateRefCAS updates refs/heads/<branch> with compare-and-swap semantics.
// An empty expectedOld requires the branch to not exist yet.
func UpdateRefCAS(ctx context.Context, repoDir, branch, newCommit, expectedOld string) error {
	if err := validateBranch(branch); err != nil {
		return err
	}
	if !gitObjectIDPattern.MatchString(newCommit) {
		return fmt.Errorf("invalid new commit id %q", newCommit)
	}
	expected := expectedOld
	if expected == "" {
		expected = strings.Repeat("0", 40)
	} else if !gitObjectIDPattern.MatchString(expected) {
		return fmt.Errorf("invalid expected commit id %q", expectedOld)
	}
	_, err := runGit(ctx, repoDir, nil, nil, "update-ref", "refs/heads/"+branch, newCommit, expected)
	return err
}

// FindCommitByIntent finds the newest commit on branch carrying the exact
// Parametron-Intent trailer for idempotencyKey. It returns an empty string when
// no such commit exists.
func FindCommitByIntent(ctx context.Context, repoDir, branch, idempotencyKey string) (string, error) {
	if idempotencyKey == "" || strings.ContainsAny(idempotencyKey, "\r\n") {
		return "", fmt.Errorf("idempotency key is required and must not contain newlines")
	}
	_, exists, err := Head(ctx, repoDir, branch)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", nil
	}
	result, err := runGit(ctx, repoDir, nil, nil, "log", "refs/heads/"+branch, "--format=%H%x1f%B%x1e")
	if err != nil {
		return "", err
	}
	target := intentTrailerKey + idempotencyKey
	for _, record := range strings.Split(string(result.stdout), "\x1e") {
		record = strings.TrimSpace(record)
		if record == "" {
			continue
		}
		parts := strings.SplitN(record, "\x1f", 2)
		if len(parts) != 2 {
			continue
		}
		commit := strings.TrimSpace(parts[0])
		for _, line := range strings.Split(parts[1], "\n") {
			if strings.TrimSpace(line) == target {
				return commit, nil
			}
		}
	}
	return "", nil
}

// BranchRef is one branch ref and its head commit.
type BranchRef struct {
	Name   string
	Commit string
}

// ListBranches returns all existing refs under refs/heads sorted by name.
func ListBranches(ctx context.Context, repoDir string) ([]BranchRef, error) {
	result, err := runGit(ctx, repoDir, nil, nil, "for-each-ref", "--format=%(refname:short)%00%(objectname)", "refs/heads")
	if err != nil {
		return nil, err
	}
	refs := make([]BranchRef, 0)
	for _, line := range strings.Split(string(result.stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("malformed branch ref record %q", line)
		}
		name := strings.TrimSpace(parts[0])
		commit := strings.TrimSpace(parts[1])
		if err := validateBranch(name); err != nil {
			return nil, err
		}
		if !gitObjectIDPattern.MatchString(commit) {
			return nil, fmt.Errorf("unexpected branch object id %q", commit)
		}
		refs = append(refs, BranchRef{Name: name, Commit: commit})
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	return refs, nil
}

// DeleteRefCAS deletes refs/heads/<branch> only when it currently points at
// expectedCommit. An empty expectedCommit is rejected to preserve CAS safety.
func DeleteRefCAS(ctx context.Context, repoDir, branch, expectedCommit string) error {
	if err := validateBranch(branch); err != nil {
		return err
	}
	if !gitObjectIDPattern.MatchString(expectedCommit) {
		return fmt.Errorf("invalid expected commit id %q", expectedCommit)
	}
	_, err := runGit(ctx, repoDir, nil, nil, "update-ref", "-d", "refs/heads/"+branch, expectedCommit)
	return err
}
