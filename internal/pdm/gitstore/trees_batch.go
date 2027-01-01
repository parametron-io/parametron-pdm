package gitstore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

// ListTreeFilesAtObjects returns the union of files reachable from the commit
// trees of the given captured Git object ids. Annotated tags are peeled to
// commits; non-commit objects contribute no files. Each repository is read
// with a single `git cat-file --batch` process, and every commit, tree and blob
// object is read at most once regardless of how many branches reference it.
func ListTreeFilesAtObjects(ctx context.Context, repoDir string, objectIDs []string) ([]TreeFile, error) {
	if len(objectIDs) == 0 {
		return []TreeFile{}, nil
	}
	roots := make([]string, 0, len(objectIDs))
	seenRoot := map[string]bool{}
	for _, object := range objectIDs {
		if !gitObjectIDPattern.MatchString(object) {
			return nil, fmt.Errorf("invalid object id %q", object)
		}
		if !seenRoot[object] {
			seenRoot[object] = true
			roots = append(roots, object)
		}
	}
	sort.Strings(roots)
	batch, err := startCatFileBatch(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	success := false
	defer func() {
		if !success {
			batch.kill()
		}
	}()

	cache := newBatchTreeCache(batch)
	files := make(map[string]TreeFile)
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		commit, ok, err := cache.resolveCommit(root)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if err := cache.walkCommit(commit, files); err != nil {
			return nil, err
		}
	}
	if err := batch.close(); err != nil {
		return nil, err
	}
	success = true
	result := make([]TreeFile, 0, len(files))
	for _, file := range files {
		result = append(result, file)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Path != result[j].Path {
			return result[i].Path < result[j].Path
		}
		if result[i].SHA256 != result[j].SHA256 {
			return result[i].SHA256 < result[j].SHA256
		}
		return result[i].SizeBytes < result[j].SizeBytes
	})
	return result, nil
}

type smallGitObject struct {
	found   bool
	typ     string
	content []byte
}

type blobIdentity struct {
	digest string
	size   int64
}

type treeEntry struct {
	mode string
	name string
	oid  string
}

type batchTreeCache struct {
	batch       *catFileBatch
	small       map[string]smallGitObject
	blobs       map[string]blobIdentity
	commits     map[string]bool
	treeEntries map[string][]treeEntry
}

func newBatchTreeCache(batch *catFileBatch) *batchTreeCache {
	return &batchTreeCache{
		batch:       batch,
		small:       map[string]smallGitObject{},
		blobs:       map[string]blobIdentity{},
		commits:     map[string]bool{},
		treeEntries: map[string][]treeEntry{},
	}
}

func (c *batchTreeCache) readSmall(oid string) (smallGitObject, error) {
	if object, ok := c.small[oid]; ok {
		return object, nil
	}
	object, err := c.batch.readSmallObject(oid)
	if err != nil {
		return smallGitObject{}, err
	}
	c.small[oid] = object
	return object, nil
}

func (c *batchTreeCache) resolveCommit(oid string) (string, bool, error) {
	for depth := 0; depth < 8; depth++ {
		object, err := c.readSmall(oid)
		if err != nil {
			return "", false, err
		}
		if !object.found {
			return "", false, nil
		}
		switch object.typ {
		case "commit":
			return oid, true, nil
		case "tag":
			target := ""
			for _, line := range strings.Split(string(object.content), "\n") {
				if strings.HasPrefix(line, "object ") {
					target = strings.TrimSpace(strings.TrimPrefix(line, "object "))
					break
				}
			}
			if !gitObjectIDPattern.MatchString(target) {
				return "", false, fmt.Errorf("malformed tag object %s", oid)
			}
			oid = target
		default:
			return "", false, nil
		}
	}
	return "", false, fmt.Errorf("tag chain too deep for %s", oid)
}

func (c *batchTreeCache) walkCommit(commit string, files map[string]TreeFile) error {
	if c.commits[commit] {
		return nil
	}
	c.commits[commit] = true
	object, err := c.readSmall(commit)
	if err != nil {
		return err
	}
	if !object.found || object.typ != "commit" {
		return fmt.Errorf("captured object %s is not a commit", commit)
	}
	tree := ""
	for _, line := range strings.Split(string(object.content), "\n") {
		if strings.HasPrefix(line, "tree ") {
			tree = strings.TrimSpace(strings.TrimPrefix(line, "tree "))
			break
		}
	}
	if !gitObjectIDPattern.MatchString(tree) {
		return fmt.Errorf("commit %s has invalid tree id %q", commit, tree)
	}
	return c.walkTree(tree, "", files)
}

func (c *batchTreeCache) entries(treeOID string) ([]treeEntry, error) {
	if entries, ok := c.treeEntries[treeOID]; ok {
		return entries, nil
	}
	object, err := c.readSmall(treeOID)
	if err != nil {
		return nil, err
	}
	if !object.found || object.typ != "tree" {
		return nil, fmt.Errorf("git tree object %s is missing or not a tree", treeOID)
	}
	entries, err := parseTreeObject(object.content)
	if err != nil {
		return nil, fmt.Errorf("parse tree %s: %w", treeOID, err)
	}
	c.treeEntries[treeOID] = entries
	return entries, nil
}

func (c *batchTreeCache) walkTree(treeOID, prefix string, files map[string]TreeFile) error {
	entries, err := c.entries(treeOID)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := prefix + entry.name
		switch entry.mode {
		case "040000", "40000":
			if err := c.walkTree(entry.oid, path+"/", files); err != nil {
				return err
			}
		case "160000":
			return fmt.Errorf("unsupported gitlink tree entry %q", path)
		default:
			if !strings.HasPrefix(entry.mode, "100") && entry.mode != "120000" {
				return fmt.Errorf("unsupported tree entry %q mode %s", path, entry.mode)
			}
			identity, ok := c.blobs[entry.oid]
			if !ok {
				identity, err = c.batch.readBlobIdentity(entry.oid)
				if err != nil {
					return err
				}
				c.blobs[entry.oid] = identity
			}
			key := path + "\x00" + identity.digest + "\x00" + strconv.FormatInt(identity.size, 10)
			files[key] = TreeFile{Path: path, SHA256: identity.digest, SizeBytes: identity.size}
		}
	}
	return nil
}

func parseTreeObject(content []byte) ([]treeEntry, error) {
	entries := make([]treeEntry, 0)
	remaining := content
	for len(remaining) > 0 {
		space := bytes.IndexByte(remaining, ' ')
		if space <= 0 {
			return nil, fmt.Errorf("malformed tree entry mode")
		}
		mode := string(remaining[:space])
		remaining = remaining[space+1:]
		nul := bytes.IndexByte(remaining, 0)
		if nul < 0 {
			return nil, fmt.Errorf("malformed tree entry name")
		}
		name := string(remaining[:nul])
		remaining = remaining[nul+1:]
		if len(remaining) < 20 {
			return nil, fmt.Errorf("truncated tree entry object id")
		}
		oid := hex.EncodeToString(remaining[:20])
		remaining = remaining[20:]
		entries = append(entries, treeEntry{mode: mode, name: name, oid: oid})
	}
	return entries, nil
}

type catFileBatch struct {
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	stdinWriter *bufio.Writer
	stdout      *bufio.Reader
	stderr      *bytes.Buffer
	done        bool
}

func startCatFileBatch(ctx context.Context, repoDir string) (*catFileBatch, error) {
	command := exec.CommandContext(ctx, "git", gitNoGCArgs("--git-dir", repoDir, "cat-file", "--batch")...)
	command.Env = gitNoGCEnv()
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &bytes.Buffer{}
	command.Stderr = stderr
	if err := command.Start(); err != nil {
		return nil, err
	}
	return &catFileBatch{
		cmd:         command,
		stdin:       stdin,
		stdinWriter: bufio.NewWriter(stdin),
		stdout:      bufio.NewReaderSize(stdout, 32*1024),
		stderr:      stderr,
	}, nil
}

func (b *catFileBatch) writeQuery(oid string) error {
	if _, err := b.stdinWriter.WriteString(oid + "\n"); err != nil {
		return err
	}
	return b.stdinWriter.Flush()
}

func (b *catFileBatch) readHeader(oid string) (string, int64, bool, error) {
	if err := b.writeQuery(oid); err != nil {
		return "", 0, false, err
	}
	line, err := b.stdout.ReadString('\n')
	if err != nil {
		return "", 0, false, err
	}
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	if strings.HasSuffix(line, " missing") {
		return "", 0, false, nil
	}
	fields := strings.Fields(line)
	if len(fields) < 3 {
		return "", 0, false, fmt.Errorf("malformed git cat-file header %q", line)
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return "", 0, false, fmt.Errorf("malformed git cat-file size in %q", line)
	}
	return fields[1], size, true, nil
}

func (b *catFileBatch) consumeNewline() error {
	value, err := b.stdout.ReadByte()
	if err != nil {
		return err
	}
	if value != '\n' {
		return fmt.Errorf("malformed git cat-file object terminator")
	}
	return nil
}

func (b *catFileBatch) readSmallObject(oid string) (smallGitObject, error) {
	typ, size, found, err := b.readHeader(oid)
	if err != nil || !found {
		return smallGitObject{}, err
	}
	if typ == "blob" {
		return smallGitObject{}, fmt.Errorf("unexpected blob query in small object reader: %s", oid)
	}
	if size > 64<<20 {
		return smallGitObject{}, fmt.Errorf("git object %s is unexpectedly large: %d", oid, size)
	}
	content := make([]byte, size)
	if _, err := io.ReadFull(b.stdout, content); err != nil {
		return smallGitObject{}, err
	}
	if err := b.consumeNewline(); err != nil {
		return smallGitObject{}, err
	}
	return smallGitObject{found: true, typ: typ, content: content}, nil
}

func (b *catFileBatch) readBlobIdentity(oid string) (blobIdentity, error) {
	typ, size, found, err := b.readHeader(oid)
	if err != nil {
		return blobIdentity{}, err
	}
	if !found {
		return blobIdentity{}, fmt.Errorf("git blob %s is missing", oid)
	}
	if typ != "blob" {
		return blobIdentity{}, fmt.Errorf("git object %s is %s, not a blob", oid, typ)
	}
	if size < 1024 {
		content := make([]byte, size)
		if _, err := io.ReadFull(b.stdout, content); err != nil {
			return blobIdentity{}, err
		}
		if err := b.consumeNewline(); err != nil {
			return blobIdentity{}, err
		}
		if digest, lfsSize, ok := parseLFSContent(content); ok {
			return blobIdentity{digest: digest, size: lfsSize}, nil
		}
		sum := sha256.Sum256(content)
		return blobIdentity{digest: hex.EncodeToString(sum[:]), size: size}, nil
	}
	hasher := sha256.New()
	if _, err := io.CopyN(hasher, b.stdout, size); err != nil {
		return blobIdentity{}, err
	}
	if err := b.consumeNewline(); err != nil {
		return blobIdentity{}, err
	}
	return blobIdentity{digest: hex.EncodeToString(hasher.Sum(nil)), size: size}, nil
}

func (b *catFileBatch) close() error {
	if b.done {
		return nil
	}
	b.done = true
	_ = b.stdinWriter.Flush()
	_ = b.stdin.Close()
	if err := b.cmd.Wait(); err != nil {
		return fmt.Errorf("git cat-file --batch: %w: %s", err, strings.TrimSpace(b.stderr.String()))
	}
	return nil
}

func (b *catFileBatch) kill() {
	if b.done {
		return
	}
	b.done = true
	if b.cmd.Process != nil {
		_ = b.cmd.Process.Kill()
	}
	_ = b.cmd.Wait()
}
