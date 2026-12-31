package gitstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math/rand"
	"testing"
	"time"
)

type chunkedReader struct {
	data  []byte
	chunk int
	reads int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	if len(p) > r.chunk {
		p = p[:r.chunk]
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	r.reads++
	return n, nil
}

func TestClassifyContentStreamMatchesByteRuleAcrossChunks(t *testing.T) {
	emoji := []byte("x\U0001F600y")
	euro := []byte("A\u20acB")
	cases := []struct {
		name    string
		content []byte
		chunks  []int
	}{
		{name: "empty", content: []byte{}, chunks: []int{1}},
		{name: "utf8 euro split across reads", content: euro, chunks: []int{2}},
		{name: "utf8 emoji split across reads", content: emoji, chunks: []int{3, 1}},
		{name: "valid replacement rune", content: []byte("\uFFFD"), chunks: []int{1}},
		{name: "zero byte only at very end", content: []byte("plain text\x00"), chunks: []int{4}},
		{name: "invalid utf8 only at very end", content: append([]byte("plain text"), 0xff), chunks: []int{3}},
		{name: "zero byte at beginning", content: []byte{0, 'a', 'b', 'c'}, chunks: []int{2}},
		{name: "invalid utf8 in middle", content: []byte{'a', 0xfe, 'b'}, chunks: []int{1}},
		{name: "overlong utf8", content: []byte{0xc0, 0xaf}, chunks: []int{1}},
		{name: "multiline text", content: []byte("line1\nline2\nline3\n"), chunks: []int{3}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sum := sha256.Sum256(tc.content)
			wantDigest := hex.EncodeToString(sum[:])
			chunk := tc.chunks[0]
			reader := &chunkedReader{data: append([]byte(nil), tc.content...), chunk: chunk}
			info, err := ClassifyContentStream(context.Background(), reader)
			if err != nil {
				t.Fatalf("ClassifyContentStream: %v", err)
			}
			if info.Binary != isBinaryContent(tc.content) {
				t.Fatalf("binary = %v, want %v for %q", info.Binary, isBinaryContent(tc.content), tc.content)
			}
			if info.SizeBytes != int64(len(tc.content)) {
				t.Fatalf("size = %d, want %d", info.SizeBytes, len(tc.content))
			}
			if info.SHA256 != wantDigest {
				t.Fatalf("sha256 = %s, want %s", info.SHA256, wantDigest)
			}
			if len(reader.data) != 0 {
				t.Fatalf("reader had %d unread bytes; stream must be read to EOF", len(reader.data))
			}
		})
	}
}

func TestClassifyContentStreamRandomizedMatchesByteRule(t *testing.T) {
	rng := rand.New(rand.NewSource(139))
	for iter := 0; iter < 300; iter++ {
		size := rng.Intn(160)
		content := make([]byte, size)
		for i := range content {
			switch rng.Intn(12) {
			case 0:
				content[i] = 0
			case 1:
				content[i] = []byte{0xff, 0xfe, 0xc0, 0xaf, 0x80}[rng.Intn(5)]
			default:
				content[i] = byte(0x20 + rng.Intn(0x5f))
			}
		}
		chunk := 1 + rng.Intn(9)
		reader := &chunkedReader{data: append([]byte(nil), content...), chunk: chunk}
		info, err := ClassifyContentStream(context.Background(), reader)
		if err != nil {
			t.Fatalf("iter %d: %v", iter, err)
		}
		sum := sha256.Sum256(content)
		if info.Binary != isBinaryContent(content) || info.SizeBytes != int64(size) ||
			info.SHA256 != hex.EncodeToString(sum[:]) || len(reader.data) != 0 {
			t.Fatalf("iter %d chunk=%d content=%x: info=%+v want binary=%v", iter, chunk, content, info, isBinaryContent(content))
		}
	}
}

func TestListTreeFilesStreamsSmallAndLargeBlobIdentities(t *testing.T) {
	ctx := context.Background()
	repoDir, err := InitBare(ctx, t.TempDir(), 1, "main")
	if err != nil {
		t.Fatalf("InitBare: %v", err)
	}
	text1024 := bytes.Repeat([]byte("a"), 1024)
	text2000 := bytes.Repeat([]byte("b"), 2000)
	binary := []byte{0, 'b', 'i', 'n'}
	digest := func(content []byte) string {
		sum := sha256.Sum256(content)
		return hex.EncodeToString(sum[:])
	}
	commit, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, IdempotencyKey: "list-tree-stream", Message: "list", AuthorDate: time.Now().UTC(),
		Changes: []CommitChange{
			{Path: "a/empty.txt", Action: "add", Content: []byte{}},
			{Path: "a/pointer.bin", Action: "add", Content: binary, SHA256: digest(binary)},
			{Path: "a/text1024.txt", Action: "add", Content: text1024, SHA256: digest(text1024)},
			{Path: "a/text2000.txt", Action: "add", Content: text2000, SHA256: digest(text2000)},
		},
	})
	if err != nil {
		t.Fatalf("BuildCommit: %v", err)
	}
	files, err := ListTreeFiles(ctx, repoDir, commit)
	if err != nil {
		t.Fatalf("ListTreeFiles: %v", err)
	}
	want := map[string]struct {
		digest string
		size   int64
	}{
		"a/empty.txt":    {digest([]byte{}), 0},
		"a/pointer.bin":  {digest(binary), int64(len(binary))},
		"a/text1024.txt": {digest(text1024), int64(len(text1024))},
		"a/text2000.txt": {digest(text2000), int64(len(text2000))},
	}
	if len(files) != len(want) {
		t.Fatalf("ListTreeFiles returned %d files, want %d", len(files), len(want))
	}
	for _, file := range files {
		expected, ok := want[file.Path]
		if !ok || file.SHA256 != expected.digest || file.SizeBytes != expected.size {
			t.Fatalf("ListTreeFiles entry %+v, want %+v", file, expected)
		}
	}
}

func TestBuildCommitStreamedOpenRejectsDigestMismatch(t *testing.T) {
	ctx := context.Background()
	repoDir, err := InitBare(ctx, t.TempDir(), 1, "main")
	if err != nil {
		t.Fatalf("InitBare: %v", err)
	}
	good := []byte("checked text\n")
	sum := sha256.Sum256(good)
	_, _, err = BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, IdempotencyKey: "stream-mismatch", Message: "mismatch", AuthorDate: time.Now().UTC(),
		Changes: []CommitChange{{
			Path: "docs/a.txt", Action: "add", SHA256: hex.EncodeToString(sum[:]),
			Open: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader([]byte("OTHER\x00 content"))), nil
			},
		}},
	})
	if !errors.Is(err, ErrContentDigestMismatch) {
		t.Fatalf("BuildCommit error = %v, want ErrContentDigestMismatch", err)
	}
}

func TestBuildCommitStreamedBlobsMatchInMemoryPath(t *testing.T) {
	ctx := context.Background()
	repoDir, err := InitBare(ctx, t.TempDir(), 1, "main")
	if err != nil {
		t.Fatalf("InitBare: %v", err)
	}
	text := []byte("hello \u20ac world\nline two\n")
	textSum := sha256.Sum256(text)
	textDigest := hex.EncodeToString(textSum[:])
	binary := []byte{0, 'b', 'i', 'n', 'a', 'r', 'y'}
	binarySum := sha256.Sum256(binary)
	binaryDigest := hex.EncodeToString(binarySum[:])
	at := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

	oldCommit, oldTree, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, IdempotencyKey: "old-way", Message: "compare blobs", AuthorDate: at,
		Changes: []CommitChange{
			{Path: "docs/empty.txt", Action: "add", Content: []byte{}},
			{Path: "docs/text.txt", Action: "add", Content: text, SHA256: textDigest},
			{Path: "bin/data.bin", Action: "add", Content: binary, SHA256: binaryDigest},
		},
	})
	if err != nil {
		t.Fatalf("BuildCommit old way: %v", err)
	}
	newCommit, newTree, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, IdempotencyKey: "old-way", Message: "compare blobs", AuthorDate: at,
		Changes: []CommitChange{
			{Path: "docs/empty.txt", Action: "add", Content: []byte{}},
			{Path: "docs/text.txt", Action: "add", SHA256: textDigest, Open: func(context.Context) (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(text)), nil
			}},
			{Path: "bin/data.bin", Action: "add", Content: StoredBlobPointer(binaryDigest, int64(len(binary))), SHA256: binaryDigest},
		},
	})
	if err != nil {
		t.Fatalf("BuildCommit streamed way: %v", err)
	}
	if newCommit != oldCommit || newTree != oldTree {
		t.Fatalf("streamed commit/tree = %s/%s, want old %s/%s", newCommit, newTree, oldCommit, oldTree)
	}
	expected := map[string][]byte{
		"docs/empty.txt": {},
		"docs/text.txt":  text,
		"bin/data.bin":   StoredBlobContent(binary, binaryDigest),
	}
	for path, want := range expected {
		got, err := FileContentAtCommit(ctx, repoDir, newCommit, path)
		if err != nil {
			t.Fatalf("FileContentAtCommit(%s): %v", path, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("blob %s = %q, want old-way blob %q", path, got, want)
		}
	}
}
