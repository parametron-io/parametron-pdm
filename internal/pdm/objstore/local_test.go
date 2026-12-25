package objstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func digestOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func TestLocalPutIsContentAddressedImmutableAndReadOnly(t *testing.T) {
	root := filepath.Join(t.TempDir(), "objects")
	store := NewLocal(root)
	ctx := context.Background()
	content := "hello object"
	digest := digestOf(content)

	info, err := store.Put(ctx, digest, strings.NewReader(content))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if info.SHA256 != digest || info.SizeBytes != int64(len(content)) {
		t.Fatalf("unexpected info: %+v", info)
	}

	path := filepath.Join(root, digest[:2], digest)
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat stored object: %v", err)
	}
	if stat.Mode().Perm()&0o222 != 0 {
		t.Fatalf("stored object must be read-only; mode=%v", stat.Mode().Perm())
	}

	got, err := store.Read(ctx, digest)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if string(got) != content {
		t.Fatalf("Read = %q, want %q", got, content)
	}

	// Re-putting the same digest is idempotent and does not rewrite content.
	if _, err := store.Put(ctx, digest, strings.NewReader("ignored because object exists")); err != nil {
		t.Fatalf("second Put: %v", err)
	}
	again, err := store.Read(ctx, digest)
	if err != nil {
		t.Fatalf("Read after second Put: %v", err)
	}
	if string(again) != content {
		t.Fatalf("existing object content was modified: %q", again)
	}
}

func TestLocalPutRejectsDigestMismatchAndInvalidDigest(t *testing.T) {
	store := NewLocal(filepath.Join(t.TempDir(), "objects"))
	ctx := context.Background()

	_, err := store.Put(ctx, digestOf("expected"), strings.NewReader("actual"))
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("err = %v, want ErrDigestMismatch", err)
	}
	if _, err := store.Stat(ctx, digestOf("expected")); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("mismatched upload must not create object; err=%v", err)
	}
	if _, err := store.Put(ctx, "not-a-digest", strings.NewReader("x")); !errors.Is(err, ErrInvalidDigest) {
		t.Fatalf("err = %v, want ErrInvalidDigest", err)
	}
}

func TestLocalReadStatDeleteList(t *testing.T) {
	root := filepath.Join(t.TempDir(), "objects")
	store := NewLocal(root)
	ctx := context.Background()
	first := digestOf("first")
	second := digestOf("second")
	for _, content := range []string{"second", "first"} {
		if _, err := store.Put(ctx, digestOf(content), bytes.NewReader([]byte(content))); err != nil {
			t.Fatalf("Put(%q): %v", content, err)
		}
	}

	objects, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	wantOrder := []string{first, second}
	sort.Strings(wantOrder)
	if len(objects) != 2 || objects[0].SHA256 != wantOrder[0] || objects[1].SHA256 != wantOrder[1] {
		t.Fatalf("unexpected sorted list: %+v, want %v", objects, wantOrder)
	}

	reader, err := store.Open(ctx, first)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = reader.Close()

	if err := store.Delete(ctx, first); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Stat(ctx, first); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("deleted object stat err = %v, want ErrObjectNotFound", err)
	}
	if err := store.Delete(ctx, first); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("double Delete err = %v, want ErrObjectNotFound", err)
	}
}

func TestLocalListOnMissingRootIsEmpty(t *testing.T) {
	store := NewLocal(filepath.Join(t.TempDir(), "missing"))
	objects, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(objects) != 0 {
		t.Fatalf("expected empty list, got %+v", objects)
	}
}
