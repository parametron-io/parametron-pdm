package runner_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/objstore/s3test"
	"parametron/internal/pdm/runner"
)

func transferDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func TestRunnerStreamingTransferLocalStorageSignedURLs(t *testing.T) {
	env := newPDMEnv(t)
	ctx := context.Background()
	content := bytes.Repeat([]byte("local-storage-download-"), 4096)
	digest := transferDigest(content)
	if _, err := env.objects.Put(ctx, digest, bytes.NewReader(content)); err != nil {
		t.Fatalf("seed local object: %v", err)
	}
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	getURL, _, err := presigner.PresignedURL("GET", digest, time.Now().UTC())
	if err != nil || !strings.HasPrefix(getURL, "/api/v1/objects/"+digest) {
		t.Fatalf("local presigned GET URL = %q err=%v", getURL, err)
	}
	client := &runner.Client{BaseURL: env.server.URL, HTTP: env.server.Client()}
	workspace := t.TempDir()
	destination := filepath.Join(workspace, "docs", "downloaded.bin")
	if err := client.DownloadFileToFile(ctx, getURL, destination, digest, int64(len(content))); err != nil {
		t.Fatalf("local DownloadFileToFile: %v", err)
	}
	downloaded, err := os.ReadFile(destination)
	if err != nil || !bytes.Equal(downloaded, content) {
		t.Fatalf("local downloaded content mismatch err=%v len=%d", err, len(downloaded))
	}
	entries, err := os.ReadDir(filepath.Dir(destination))
	if err != nil || len(entries) != 1 || entries[0].Name() != "downloaded.bin" {
		t.Fatalf("local download workspace entries = %v err=%v", entries, err)
	}

	uploadContent := bytes.Repeat([]byte("local-storage-upload-"), 2048)
	uploadDigest := transferDigest(uploadContent)
	sourcePath := filepath.Join(t.TempDir(), "artifact.bin")
	if err := os.WriteFile(sourcePath, uploadContent, 0o644); err != nil {
		t.Fatalf("write upload source: %v", err)
	}
	source, err := runner.PrepareUploadFile(sourcePath)
	if err != nil || source.SHA256 != uploadDigest || source.SizeBytes != int64(len(uploadContent)) {
		t.Fatalf("PrepareUploadFile = %+v err=%v", source, err)
	}
	putURL, _, err := presigner.PresignedPutURL(uploadDigest, int64(len(uploadContent)), time.Now().UTC())
	if err != nil || !strings.HasPrefix(putURL, "/api/v1/objects/"+uploadDigest) {
		t.Fatalf("local presigned PUT URL = %q err=%v", putURL, err)
	}
	if err := client.UploadFile(ctx, putURL, source); err != nil {
		t.Fatalf("local UploadFile: %v", err)
	}
	stored, err := env.objects.Read(ctx, uploadDigest)
	if err != nil || !bytes.Equal(stored, uploadContent) {
		t.Fatalf("local stored upload mismatch err=%v len=%d", err, len(stored))
	}

	// An expired local signed URL is refused and not retried.
	expiredURL, _, err := presigner.PresignedURL("GET", digest, time.Now().UTC().Add(-2*objstore.DefaultPresignTTL))
	if err != nil {
		t.Fatalf("expired presign: %v", err)
	}
	err = client.DownloadFileToFile(ctx, expiredURL, filepath.Join(t.TempDir(), "expired.bin"), digest, int64(len(content)))
	if err == nil || !strings.Contains(err.Error(), "403") && !strings.Contains(err.Error(), "invalid_presigned_url") {
		t.Fatalf("expired local URL error = %v", err)
	}
	// Wrong expected digest fails through the same local signed URL after retries.
	wrongDigest := strings.Repeat("0", 64)
	badDestination := filepath.Join(t.TempDir(), "bad.bin")
	if err := client.DownloadFileToFile(ctx, getURL, badDestination, wrongDigest, int64(len(content))); err == nil {
		t.Fatal("expected local digest mismatch error")
	}
	if _, statErr := os.Stat(badDestination); !os.IsNotExist(statErr) {
		t.Fatalf("failed local download left destination: %v", statErr)
	}
}

func TestRunnerStreamingTransferFakeS3DirectSignedURLs(t *testing.T) {
	ctx := context.Background()
	fake := s3test.New()
	defer fake.Close()
	s3Store, err := objstore.NewS3(objstore.S3Config{
		Endpoint: fake.URL(), Bucket: "pdm-objects", Region: "us-east-1",
		AccessKeyID: "test-access", SecretAccessKey: "test-secret",
		PathStyle: true, Timeout: 5 * time.Second, Retries: 0,
		HTTPClient: fake.HTTP.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}
	presigner := objstore.NewS3Presigner(s3Store, time.Minute)
	content := bytes.Repeat([]byte("fake-s3-download-"), 4096)
	digest := transferDigest(content)
	if _, err := s3Store.Put(ctx, digest, bytes.NewReader(content)); err != nil {
		t.Fatalf("seed fake S3 object: %v", err)
	}
	getURL, _, err := presigner.PresignedURL("GET", digest, time.Now().UTC())
	if err != nil || !strings.HasPrefix(getURL, fake.URL()+"/pdm-objects/") {
		t.Fatalf("presigned S3 GET URL = %q err=%v", getURL, err)
	}
	// BaseURL points at an unrelated address so only direct absolute S3 signed
	// URLs can succeed.
	client := &runner.Client{BaseURL: "http://pdm.invalid", HTTP: fake.HTTP.Client()}
	destination := filepath.Join(t.TempDir(), "download.bin")
	if err := client.DownloadFileToFile(ctx, getURL, destination, digest, int64(len(content))); err != nil {
		t.Fatalf("S3 DownloadFileToFile: %v", err)
	}
	downloaded, err := os.ReadFile(destination)
	if err != nil || !bytes.Equal(downloaded, content) {
		t.Fatalf("S3 downloaded content mismatch err=%v len=%d", err, len(downloaded))
	}

	uploadContent := bytes.Repeat([]byte("fake-s3-upload-"), 2048)
	uploadDigest := transferDigest(uploadContent)
	sourcePath := filepath.Join(t.TempDir(), "artifact.bin")
	if err := os.WriteFile(sourcePath, uploadContent, 0o644); err != nil {
		t.Fatalf("write upload source: %v", err)
	}
	source, err := runner.PrepareUploadFile(sourcePath)
	if err != nil {
		t.Fatalf("PrepareUploadFile: %v", err)
	}
	putURL, _, err := presigner.PresignedURL("PUT", uploadDigest, time.Now().UTC())
	if err != nil || !strings.HasPrefix(putURL, fake.URL()+"/pdm-objects/") {
		t.Fatalf("presigned S3 PUT URL = %q err=%v", putURL, err)
	}
	if err := client.UploadFile(ctx, putURL, source); err != nil {
		t.Fatalf("S3 UploadFile: %v", err)
	}
	stored, err := s3Store.Read(ctx, uploadDigest)
	if err != nil || !bytes.Equal(stored, uploadContent) {
		t.Fatalf("S3 stored upload mismatch err=%v len=%d", err, len(stored))
	}
	// Wrong expected digest fails when streaming from the fake S3 server.
	badDestination := filepath.Join(t.TempDir(), "bad.bin")
	if err := client.DownloadFileToFile(ctx, getURL, badDestination, strings.Repeat("0", 64), int64(len(content))); err == nil {
		t.Fatal("expected fake S3 digest mismatch error")
	}
	if _, statErr := os.Stat(badDestination); !os.IsNotExist(statErr) {
		t.Fatalf("failed fake S3 download left destination: %v", statErr)
	}
}

func TestRunnerUploadEmptyFileFakeS3(t *testing.T) {
	ctx := context.Background()
	fake := s3test.New()
	defer fake.Close()
	s3Store, err := objstore.NewS3(objstore.S3Config{
		Endpoint: fake.URL(), Bucket: "pdm-objects", Region: "us-east-1",
		AccessKeyID: "test-access", SecretAccessKey: "test-secret",
		PathStyle: true, Timeout: 5 * time.Second, Retries: 0,
		HTTPClient: fake.HTTP.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}
	presigner := objstore.NewS3Presigner(s3Store, time.Minute)
	sourcePath := filepath.Join(t.TempDir(), "empty.bin")
	if err := os.WriteFile(sourcePath, nil, 0o644); err != nil {
		t.Fatalf("write empty source: %v", err)
	}
	source, err := runner.PrepareUploadFile(sourcePath)
	if err != nil {
		t.Fatalf("PrepareUploadFile: %v", err)
	}
	if source.SizeBytes != 0 || source.SHA256 != transferDigest(nil) {
		t.Fatalf("empty source = %+v", source)
	}
	putURL, _, err := presigner.PresignedURL("PUT", source.SHA256, time.Now().UTC())
	if err != nil {
		t.Fatalf("presign PUT: %v", err)
	}
	client := &runner.Client{BaseURL: "http://pdm.invalid", HTTP: fake.HTTP.Client()}
	if err := client.UploadFile(ctx, putURL, source); err != nil {
		t.Fatalf("empty S3 UploadFile: %v", err)
	}
	stored, err := s3Store.Read(ctx, source.SHA256)
	if err != nil || len(stored) != 0 {
		t.Fatalf("stored empty object = %d bytes err=%v", len(stored), err)
	}
}
