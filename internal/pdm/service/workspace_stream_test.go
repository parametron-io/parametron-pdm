package service_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/objstore/s3test"
	"parametron/internal/pdm/service"
)

type chunkedObjectStore struct {
	objstore.Store
	chunk int
}

func (s chunkedObjectStore) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	reader, err := s.Store.Open(ctx, digest)
	if err != nil {
		return nil, err
	}
	return &chunkedReadCloser{ReadCloser: reader, chunk: s.chunk}, nil
}

type switchingContentStore struct {
	objstore.Store
	target      string
	alternative []byte
	switchAt    int32
	opens       atomic.Int32
}

func (s *switchingContentStore) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	if digest == s.target && s.opens.Add(1) >= s.switchAt {
		return io.NopCloser(bytes.NewReader(s.alternative)), nil
	}
	return s.Store.Open(ctx, digest)
}

type chunkedReadCloser struct {
	io.ReadCloser
	chunk int
}

func (r *chunkedReadCloser) Read(p []byte) (int, error) {
	if len(p) > r.chunk {
		p = p[:r.chunk]
	}
	return r.ReadCloser.Read(p)
}

func checkinStreamFixture(t *testing.T, chunk int) (fixture, model.User, model.Repository) {
	t.Helper()
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	ownedProject(t, fx, owner, "stream", "private")
	repo, err := fx.service.CreateRepository(context.Background(), owner, "stream", service.CreateRepositoryInput{Slug: "repo"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	if chunk > 0 {
		fx.service = service.New(fx.store, fx.gitRoot, chunkedObjectStore{Store: fx.objects, chunk: chunk}, fx.presigner)
	}
	return fx, owner, repo
}

func checkinAddedFile(t *testing.T, fx fixture, actor model.User, repoID int64, path, key string, content []byte) service.CheckinResult {
	t.Helper()
	digest := uploadObject(t, fx, content)
	checkout := mustCheckout(t, fx, actor, repoID, path)
	result, err := fx.service.Checkin(context.Background(), actor, repoID, service.CheckinInput{
		BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: key,
		Changes: []model.CheckinChange{{Path: path, Action: "add", SHA256: digest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("Checkin(%s): %v", path, err)
	}
	mustRelease(t, fx, actor, repoID, checkout.LockGroupID)
	return result
}

func TestCheckinStreamsTextBinaryAndEdgeContentWithOldWayBlobs(t *testing.T) {
	largeText := bytes.Repeat([]byte("0123456789abcdef\n"), (8<<20)/17+1)[:8<<20]
	cases := []struct {
		name    string
		chunk   int
		content []byte
	}{
		{name: "utf8 split between two reads", chunk: 2, content: []byte("A\u20acB\n")},
		{name: "zero byte only at very end", chunk: 5, content: append([]byte("valid text\n"), 0)},
		{name: "invalid utf8 only at very end", chunk: 4, content: append([]byte("valid text\n"), 0xff)},
		{name: "empty file", chunk: 1, content: []byte{}},
		{name: "large text file", chunk: 64 * 1024, content: largeText},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx, owner, repo := checkinStreamFixture(t, tc.chunk)
			path := "docs/file.dat"
			result := checkinAddedFile(t, fx, owner, repo.ID, path, "key-"+strings.ReplaceAll(tc.name, " ", "-"), tc.content)
			digest := digestBytes(tc.content)
			expected := gitstore.StoredBlobContent(tc.content, digest)
			repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
			blob, err := gitstore.FileContentAtCommit(context.Background(), repoDir, result.CommitSHA, path)
			if err != nil {
				t.Fatalf("FileContentAtCommit: %v", err)
			}
			if !bytes.Equal(blob, expected) {
				t.Fatalf("git blob does not match old-way blob: got %d bytes, want %d bytes (binary=%v)",
					len(blob), len(expected), strings.HasPrefix(string(expected), "version https://git-lfs.github.com/"))
			}
			expectedBinary := len(tc.content) > 0 && (bytes.IndexByte(tc.content, 0) >= 0 || !utf8.Valid(tc.content))
			if expectedBinary && !strings.HasPrefix(string(blob), "version https://git-lfs.github.com/spec/v1\noid sha256:"+digest+"\nsize ") {
				t.Fatalf("binary blob is not the expected LFS pointer: %q", string(blob))
			}
			if !expectedBinary && !bytes.Equal(blob, tc.content) {
				t.Fatalf("text blob is not raw content")
			}
			if len(tc.content) == 0 && len(blob) != 0 {
				t.Fatalf("empty file blob = %q, want empty", string(blob))
			}
		})
	}
}

func TestCheckinRejectsObjectChangedBetweenClassificationAndGitRead(t *testing.T) {
	fx, owner, _, repo, mainCommit := branchProjectFixture(t)
	ctx := context.Background()
	branch := "second-read-checkin"
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: branch, StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	checkout, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Branch: branch, Paths: []string{"a.txt"}}, apiMeta())
	if err != nil {
		t.Fatalf("Checkout: %v", err)
	}
	content := []byte("checked text\n")
	digest := uploadObject(t, fx, content)
	switching := &switchingContentStore{
		Store: fx.objects, target: digest, switchAt: 2,
		alternative: []byte("OTHER\x00 content"),
	}
	fx.service = service.New(fx.store, fx.gitRoot, switching, fx.presigner)
	_, err = fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		Branch: branch, BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: "second-read-checkin",
		Changes: []model.CheckinChange{{Path: "a.txt", Action: "add", SHA256: digest}},
	}, apiMeta())
	if err == nil {
		t.Fatal("check-in with changed second read unexpectedly succeeded")
	}
	if model.Code(err) != "storage_failed" || !strings.Contains(err.Error(), "read object content failed") {
		t.Fatalf("check-in error = %v (code %s), want storage_failed read object content failed", err, model.Code(err))
	}
	if switching.opens.Load() < 2 {
		t.Fatalf("object opens = %d, want at least 2", switching.opens.Load())
	}
	branchInfo, err := fx.service.GetBranch(ctx, owner, repo.ID, branch)
	if err != nil || branchInfo.HeadCommitSHA != mainCommit {
		t.Fatalf("branch moved after changed second read: branch=%+v err=%v want %s", branchInfo, err, mainCommit)
	}
	var reservations int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_quota_reservations WHERE owner_kind = 'checkin'`).Scan(&reservations); err != nil || reservations != 0 {
		t.Fatalf("check-in quota reservations = %d err=%v, want 0", reservations, err)
	}
	_, _ = fx.service.ReleaseLockGroup(ctx, owner, repo.ID, checkout.LockGroupID, apiMeta())
}

func TestMergeRejectsObjectChangedBetweenClassificationAndGitRead(t *testing.T) {
	fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	ctx := context.Background()
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "seed-other", "docs/other.txt", []byte("base other\n"), "add")
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "second-read-merge", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	sourceContent := []byte("source text\n")
	sourceDigest := uploadObject(t, fx, sourceContent)
	_ = commitBranchFile(t, fx, owner, repo.ID, "second-read-merge", "feature-a", "docs/a.txt", sourceContent, "modify")
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "main-other", "docs/other.txt", []byte("main other\n"), "modify")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Second read merge", SourceBranch: "second-read-merge", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("AddPullRequestReview: %v", err)
	}
	mainHead := branchHead(t, fx, repo.ID, "main")
	// Release first classifies the source file for mergeability and again for the
	// merge plan; the third open is the Git streaming read in BuildCommit.
	switching := &switchingContentStore{
		Store: fx.objects, target: sourceDigest, switchAt: 3,
		alternative: []byte("OTHER\x00 content"),
	}
	fx.service = service.New(fx.store, fx.gitRoot, switching, fx.presigner)
	_, err = fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err == nil {
		t.Fatal("merge with changed second read unexpectedly succeeded")
	}
	if model.Code(err) != "storage_failed" || !strings.Contains(err.Error(), "read merge content failed") {
		t.Fatalf("merge error = %v (code %s), want storage_failed read merge content failed", err, model.Code(err))
	}
	if switching.opens.Load() < 3 {
		t.Fatalf("object opens = %d, want at least 3", switching.opens.Load())
	}
	if head := branchHead(t, fx, repo.ID, "main"); head != mainHead {
		t.Fatalf("merge moved target branch: got %s want %s", head, mainHead)
	}
}

func TestCheckinRejectsCorruptS3ObjectWithoutMovingBranch(t *testing.T) {
	fx, owner, _, repo, mainCommit := branchProjectFixture(t)
	ctx := context.Background()
	fake := s3test.New()
	defer fake.Close()
	s3Store, s3Service := newS3TestService(t, fx, fake)
	infos, err := fx.objects.List(ctx)
	if err != nil {
		t.Fatalf("list local objects: %v", err)
	}
	for _, info := range infos {
		reader, err := fx.objects.Open(ctx, info.SHA256)
		if err != nil {
			t.Fatalf("open local object: %v", err)
		}
		_, putErr := s3Store.Put(ctx, info.SHA256, reader)
		_ = reader.Close()
		if putErr != nil {
			t.Fatalf("seed S3 object: %v", putErr)
		}
	}
	branch := "corrupt-object"
	if _, err := s3Service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: branch, StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	checkout, err := s3Service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Branch: branch, Paths: []string{"bad.bin"}}, apiMeta())
	if err != nil {
		t.Fatalf("Checkout: %v", err)
	}
	expected := []byte("expected good content")
	digest := digestBytes(expected)
	// Wrong object starts with a zero byte; the server must still read the whole
	// stream and reject the digest mismatch instead of stopping at the zero.
	wrong := []byte{0, 'w', 'r', 'o', 'n', 'g'}
	request, _ := http.NewRequest(http.MethodPut, fake.URL()+"/pdm-objects/"+digest[:2]+"/"+digest, bytes.NewReader(wrong))
	response, err := fake.HTTP.Client().Do(request)
	if err != nil {
		t.Fatalf("put corrupt S3 object: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("put corrupt S3 object status = %d", response.StatusCode)
	}
	_, err = s3Service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		Branch: branch, BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: "corrupt-checkin",
		Changes: []model.CheckinChange{{Path: "bad.bin", Action: "add", SHA256: digest}},
	}, apiMeta())
	if err == nil {
		t.Fatal("corrupt S3 object check-in unexpectedly succeeded")
	}
	if model.Code(err) != "storage_failed" || !strings.Contains(err.Error(), "read object content failed") {
		t.Fatalf("corrupt S3 check-in error = %v (code %s), want storage_failed read object content failed", err, model.Code(err))
	}
	// Release the checkout lock best effort; the branch must still point at the old head.
	_, _ = s3Service.ReleaseLockGroup(ctx, owner, repo.ID, checkout.LockGroupID, apiMeta())
	branchInfo, err := s3Service.GetBranch(ctx, owner, repo.ID, branch)
	if err != nil || branchInfo.HeadCommitSHA != mainCommit {
		t.Fatalf("branch moved after corrupt object: branch=%+v err=%v want %s", branchInfo, err, mainCommit)
	}
}

type patternReader struct {
	remaining int64
	block     []byte
	offset    int
}

func (r *patternReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	written := 0
	for written < len(p) {
		n := copy(p[written:], r.block[r.offset:])
		written += n
		r.offset = (r.offset + n) % len(r.block)
	}
	r.remaining -= int64(written)
	return written, nil
}

func patternContent(size int64, seed byte) ([]byte, string) {
	block := make([]byte, 64*1024)
	for i := range block {
		block[i] = byte(seed) + byte(i)
	}
	block[0] = 0
	hasher := sha256.New()
	remaining := size
	for remaining > 0 {
		chunk := int64(len(block))
		if chunk > remaining {
			chunk = remaining
		}
		_, _ = hasher.Write(block[:chunk])
		remaining -= chunk
	}
	return block, hex.EncodeToString(hasher.Sum(nil))
}

func uploadPatternObject(t *testing.T, fx fixture, digest string, size int64, block []byte) {
	t.Helper()
	if _, err := fx.objects.Put(context.Background(), digest, &patternReader{remaining: size, block: block}); err != nil {
		t.Fatalf("put large object: %v", err)
	}
}

func measurePeakHeapGrowth(t *testing.T, fn func()) int64 {
	t.Helper()
	runtime.GC()
	debug.FreeOSMemory()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	var peak atomic.Int64
	peak.Store(int64(baseline.HeapAlloc))
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				var stats runtime.MemStats
				runtime.ReadMemStats(&stats)
				current := int64(stats.HeapAlloc)
				for {
					old := peak.Load()
					if current <= old || peak.CompareAndSwap(old, current) {
						break
					}
				}
			}
		}
	}()
	fn()
	close(stop)
	<-done
	return peak.Load() - int64(baseline.HeapAlloc)
}

func largeStreamTestEnabled(t *testing.T) {
	t.Helper()
	if strings.TrimSpace(os.Getenv("PARAMETRON_LARGE_PDM_TEST")) != "1" {
		t.Skip("set PARAMETRON_LARGE_PDM_TEST=1 to run the large check-in/merge memory test")
	}
}

func TestLargeBinaryCheckinKeepsMemoryFlat(t *testing.T) {
	largeStreamTestEnabled(t)
	const size = int64(512 << 20)
	const maxGrowth = int64(64 << 20)
	block, digest := patternContent(size, 1)
	fx, owner, repo := checkinStreamFixture(t, 0)
	uploadPatternObject(t, fx, digest, size, block)
	checkout := mustCheckout(t, fx, owner, repo.ID, "parts/large.bin")
	growth := measurePeakHeapGrowth(t, func() {
		result, err := fx.service.Checkin(context.Background(), owner, repo.ID, service.CheckinInput{
			BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: "large-binary-checkin",
			Changes: []model.CheckinChange{{Path: "parts/large.bin", Action: "add", SHA256: digest}},
		}, apiMeta())
		if err != nil {
			t.Fatalf("large checkin: %v", err)
		}
		repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
		blob, err := gitstore.FileContentAtCommit(context.Background(), repoDir, result.CommitSHA, "parts/large.bin")
		if err != nil {
			t.Fatalf("large blob read: %v", err)
		}
		if !bytes.Equal(blob, gitstore.StoredBlobPointer(digest, size)) {
			t.Fatalf("large binary blob = %q, want pointer", string(blob))
		}
	})
	mustRelease(t, fx, owner, repo.ID, checkout.LockGroupID)
	t.Logf("large check-in heap growth = %d bytes", growth)
	if growth >= maxGrowth {
		t.Fatalf("large check-in heap growth = %d bytes, want < %d", growth, maxGrowth)
	}
}

func checkinStreamedChange(t *testing.T, fx fixture, actor model.User, repoID int64, branch, path, key, digest, action string) service.CheckinResult {
	t.Helper()
	ctx := context.Background()
	var checkout service.CheckoutResult
	var err error
	if branch == "" {
		checkout, err = fx.service.Checkout(ctx, actor, repoID, service.CheckoutInput{Paths: []string{path}}, apiMeta())
	} else {
		checkout, err = fx.service.Checkout(ctx, actor, repoID, service.CheckoutInput{Branch: branch, Paths: []string{path}}, apiMeta())
	}
	if err != nil {
		t.Fatalf("checkout %s/%s: %v", branch, path, err)
	}
	result, err := fx.service.Checkin(ctx, actor, repoID, service.CheckinInput{
		Branch: branch, BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: key,
		Changes: []model.CheckinChange{{Path: path, Action: action, SHA256: digest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("checkin %s/%s: %v", branch, path, err)
	}
	mustRelease(t, fx, actor, repoID, checkout.LockGroupID)
	return result
}

func TestLargeBinaryMergeKeepsMemoryFlat(t *testing.T) {
	largeStreamTestEnabled(t)
	const size = int64(512 << 20)
	const maxGrowth = int64(64 << 20)
	fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	ctx := context.Background()

	baseBlock, baseDigest := patternContent(size, 2)
	uploadPatternObject(t, fx, baseDigest, size, baseBlock)
	baseResult := checkinStreamedChange(t, fx, owner, repo.ID, "main", "parts/large.bin", "large-base", baseDigest, "add")
	if baseResult.CommitSHA == "" {
		t.Fatal("base large checkin failed")
	}
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "large-feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "main-doc-change", "docs/a.txt", []byte("main changed\n"), "modify")

	featureBlock, featureDigest := patternContent(size, 3)
	uploadPatternObject(t, fx, featureDigest, size, featureBlock)
	featureResult := checkinStreamedChange(t, fx, owner, repo.ID, "large-feature", "parts/large.bin", "large-feature", featureDigest, "modify")
	if featureResult.CommitSHA == "" {
		t.Fatal("feature large checkin failed")
	}
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Large binary merge", SourceBranch: "large-feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("AddPullRequestReview: %v", err)
	}
	var released model.WorkItem
	growth := measurePeakHeapGrowth(t, func() {
		var releaseErr error
		released, releaseErr = fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if releaseErr != nil {
			t.Fatalf("ReleasePullRequest: %v", releaseErr)
		}
	})
	if released.State != "released" {
		t.Fatalf("released state = %q, want released", released.State)
	}
	mainHead := branchHead(t, fx, repo.ID, "main")
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
	blob, err := gitstore.FileContentAtCommit(ctx, repoDir, mainHead, "parts/large.bin")
	if err != nil {
		t.Fatalf("merged blob read: %v", err)
	}
	if !bytes.Equal(blob, gitstore.StoredBlobPointer(featureDigest, size)) {
		t.Fatalf("merged large binary blob = %q, want feature pointer", string(blob))
	}
	t.Logf("large merge heap growth = %d bytes", growth)
	if growth >= maxGrowth {
		t.Fatalf("large merge heap growth = %d bytes, want < %d", growth, maxGrowth)
	}
}
