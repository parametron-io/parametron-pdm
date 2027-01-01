// Package objstore provides immutable content-addressed object storage and
// presigned URL signing. Large binaries and file contents live here; bare Git
// repositories never do.
package objstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

var (
	ErrObjectNotFound     = errors.New("object not found")
	ErrInvalidDigest      = errors.New("invalid content digest")
	ErrDigestMismatch     = errors.New("content digest mismatch")
	ErrObjectCorrupt      = errors.New("object content verification failed")
	ErrBackendUnavailable = errors.New("object storage backend unavailable")
	ErrBackendFailure     = errors.New("object storage backend failure")
)

// HealthChecker optionally lets an object store verify backend availability
// for readiness checks without listing all objects.
type HealthChecker interface {
	Check(ctx context.Context) error
}

var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Info describes one stored immutable object.
type Info struct {
	SHA256    string
	SizeBytes int64
	ModTime   time.Time
}

// Store is the object storage boundary. Implementations are content-addressed
// SHA-256 stores whose objects are never modified in place.
type Store interface {
	Put(ctx context.Context, expectedSHA256 string, reader io.Reader) (Info, error)
	Open(ctx context.Context, sha256 string) (io.ReadCloser, error)
	Read(ctx context.Context, sha256 string) ([]byte, error)
	Stat(ctx context.Context, sha256 string) (Info, error)
	Delete(ctx context.Context, sha256 string) error
	List(ctx context.Context) ([]Info, error)
	PutAdminStorageTestObject(ctx context.Context, data []byte) error
	ReadAdminStorageTestObject(ctx context.Context) ([]byte, error)
	DeleteAdminStorageTestObject(ctx context.Context) error
}

// Local is a local filesystem content-addressed adapter laid out as
// <root>/<aa>/<sha256>.
type Local struct {
	root string
}

// Describe reports the safe local backend description.
func (l *Local) Describe() StorageDescription {
	return StorageDescription{Type: "local"}
}

func (l *Local) adminTestPath() string {
	return filepath.Join(l.root, ServerStorageTestObjectName)
}

// PutAdminStorageTestObject writes the reserved admin self-test object at the
// object store root, outside the content-addressed hash namespace.
func (l *Local) PutAdminStorageTestObject(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(l.root, 0o755); err != nil {
		return fmt.Errorf("create admin test object root: %w", err)
	}
	path := l.adminTestPath()
	_ = os.Remove(path)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write admin test object: %w", err)
	}
	return ctx.Err()
}

// ReadAdminStorageTestObject reads the reserved admin self-test object.
func (l *Local) ReadAdminStorageTestObject(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(l.adminTestPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrObjectNotFound
		}
		return nil, fmt.Errorf("read admin test object: %w", err)
	}
	return data, nil
}

// DeleteAdminStorageTestObject removes the reserved admin self-test object.
func (l *Local) DeleteAdminStorageTestObject(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(l.adminTestPath()); err != nil {
		if os.IsNotExist(err) {
			return ErrObjectNotFound
		}
		return fmt.Errorf("delete admin test object: %w", err)
	}
	return nil
}

// NewLocal creates a local object store rooted at root.
func NewLocal(root string) *Local {
	return &Local{root: root}
}

func (l *Local) path(digest string) string {
	return filepath.Join(l.root, digest[:2], digest)
}

// Put stores reader content under expectedSHA256. Content is hashed while
// streaming to a temporary file and only renamed into place after the digest
// matches. Existing objects are immutable and returned unchanged.
func (l *Local) Put(ctx context.Context, expectedSHA256 string, reader io.Reader) (Info, error) {
	if !digestPattern.MatchString(expectedSHA256) {
		return Info{}, ErrInvalidDigest
	}
	if reader == nil {
		return Info{}, fmt.Errorf("object reader must not be nil")
	}

	path := l.path(expectedSHA256)
	if info, err := os.Stat(path); err == nil {
		return Info{SHA256: expectedSHA256, SizeBytes: info.Size(), ModTime: info.ModTime()}, nil
	} else if !os.IsNotExist(err) {
		return Info{}, fmt.Errorf("stat object: %w", err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Info{}, fmt.Errorf("create object directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return Info{}, fmt.Errorf("create temporary object: %w", err)
	}
	tmpPath := tmp.Name()
	discard := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), reader)
	if err != nil {
		discard()
		return Info{}, fmt.Errorf("write object: %w", err)
	}
	if err := ctx.Err(); err != nil {
		discard()
		return Info{}, err
	}
	actual := hex.EncodeToString(hasher.Sum(nil))
	if actual != expectedSHA256 {
		discard()
		return Info{}, ErrDigestMismatch
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return Info{}, fmt.Errorf("close temporary object: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o444); err != nil {
		_ = os.Remove(tmpPath)
		return Info{}, fmt.Errorf("mark object read-only: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		if info, statErr := os.Stat(path); statErr == nil {
			return Info{SHA256: expectedSHA256, SizeBytes: info.Size(), ModTime: info.ModTime()}, nil
		}
		return Info{}, fmt.Errorf("commit object: %w", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		return Info{}, fmt.Errorf("stat stored object: %w", err)
	}
	return Info{SHA256: expectedSHA256, SizeBytes: written, ModTime: info.ModTime()}, nil
}

// Open opens object content for streaming.
func (l *Local) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !digestPattern.MatchString(digest) {
		return nil, ErrInvalidDigest
	}
	file, err := os.Open(l.path(digest))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrObjectNotFound
		}
		return nil, fmt.Errorf("open object: %w", err)
	}
	return file, nil
}

// Read returns the full immutable object content.
func (l *Local) Read(ctx context.Context, digest string) ([]byte, error) {
	reader, err := l.Open(ctx, digest)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	content, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("read object: %w", err)
	}
	return content, nil
}

// Stat reports immutable object metadata.
func (l *Local) Stat(ctx context.Context, digest string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	if !digestPattern.MatchString(digest) {
		return Info{}, ErrInvalidDigest
	}
	info, err := os.Stat(l.path(digest))
	if err != nil {
		if os.IsNotExist(err) {
			return Info{}, ErrObjectNotFound
		}
		return Info{}, fmt.Errorf("stat object: %w", err)
	}
	return Info{SHA256: digest, SizeBytes: info.Size(), ModTime: info.ModTime()}, nil
}

// Delete removes an object and prunes its empty prefix directory.
func (l *Local) Delete(ctx context.Context, digest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !digestPattern.MatchString(digest) {
		return ErrInvalidDigest
	}
	path := l.path(digest)
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			return ErrObjectNotFound
		}
		return fmt.Errorf("delete object: %w", err)
	}
	_ = os.Remove(filepath.Dir(path))
	return nil
}

// Check verifies that the local object root exists and is a directory.
func (l *Local) Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Stat(l.root)
	if err != nil || !info.IsDir() {
		return ErrBackendUnavailable
	}
	return nil
}

// List returns stored objects ordered deterministically by digest.
func (l *Local) List(ctx context.Context) ([]Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	prefixes, err := os.ReadDir(l.root)
	if err != nil {
		if os.IsNotExist(err) {
			return []Info{}, nil
		}
		return nil, fmt.Errorf("list object store: %w", err)
	}

	objects := make([]Info, 0)
	for _, prefix := range prefixes {
		if !prefix.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(l.root, prefix.Name()))
		if err != nil {
			return nil, fmt.Errorf("list object prefix %q: %w", prefix.Name(), err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !digestPattern.MatchString(entry.Name()) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return nil, fmt.Errorf("stat listed object %q: %w", entry.Name(), err)
			}
			objects = append(objects, Info{
				SHA256:    entry.Name(),
				SizeBytes: info.Size(),
				ModTime:   info.ModTime().UTC(),
			})
		}
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].SHA256 < objects[j].SHA256 })
	return objects, nil
}
