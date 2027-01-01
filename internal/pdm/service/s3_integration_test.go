package service_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/objstore/s3test"
	"parametron/internal/pdm/service"
)

func newS3TestService(t *testing.T, fx fixture, server *s3test.Server) (*objstore.S3, *service.Service) {
	t.Helper()
	store, err := objstore.NewS3(objstore.S3Config{
		Endpoint: server.URL(), Bucket: "pdm-objects", Region: "us-east-1",
		AccessKeyID: "test-access", SecretAccessKey: "test-secret",
		PathStyle: true, Timeout: 5 * time.Second, Retries: 0,
		HTTPClient: server.HTTP.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}
	svc := service.NewWithObjectURLSigner(fx.store, fx.gitRoot, store, fx.presigner,
		objstore.NewS3Presigner(store, 5*time.Minute), nil)
	return store, svc
}

func TestServiceS3UploadDownloadQuotaAndGCContracts(t *testing.T) {
	fx, owner, _, repo, _ := branchProjectFixture(t)
	ctx := context.Background()
	fake := s3test.New()
	defer fake.Close()
	s3Store, s3Service := newS3TestService(t, fx, fake)
	// Copy seeded local objects to the S3 bucket.
	localInfos, err := fx.objects.List(ctx)
	if err != nil {
		t.Fatalf("list local objects: %v", err)
	}
	for _, info := range localInfos {
		content, err := fx.objects.Read(ctx, info.SHA256)
		if err != nil {
			t.Fatalf("read local object: %v", err)
		}
		if _, err := s3Store.Put(ctx, info.SHA256, bytes.NewReader(content)); err != nil {
			t.Fatalf("seed S3 object: %v", err)
		}
	}
	// Workspace checkout download links are direct S3 presigned URLs usable end-to-end.
	checkout, err := s3Service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
	if err != nil {
		t.Fatalf("S3 Checkout: %v", err)
	}
	if len(checkout.Files) != 1 || checkout.Files[0].DownloadURL == "" ||
		!strings.HasPrefix(checkout.Files[0].DownloadURL, fake.URL()+"/pdm-objects/") ||
		!strings.Contains(checkout.Files[0].DownloadURL, "X-Amz-Signature=") {
		t.Fatalf("S3 checkout download URL = %+v", checkout.Files)
	}
	resp, err := fake.HTTP.Client().Get(checkout.Files[0].DownloadURL)
	if err != nil {
		t.Fatalf("download via S3 URL: %v", err)
	}
	downloaded, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(downloaded) != "main-content\n" {
		t.Fatalf("S3 download status=%d body=%q", resp.StatusCode, downloaded)
	}
	if _, err := s3Service.ReleaseLockGroup(ctx, owner, repo.ID, checkout.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("release checkout lock: %v", err)
	}

	// Orphan GC works through S3 List/Delete while keeping referenced objects.
	orphanContent := []byte("orphan s3 object")
	orphanDigest := digestBytes(orphanContent)
	if _, err := s3Store.Put(ctx, orphanDigest, bytes.NewReader(orphanContent)); err != nil {
		t.Fatalf("put orphan S3 object: %v", err)
	}
	recovery, err := s3Service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC().Add(2 * time.Hour), IntentStaleAfter: time.Hour, OrphanGrace: 0,
	})
	if err != nil {
		t.Fatalf("S3 RunRecovery: %v", err)
	}
	if recovery.OrphanObjectsDeleted != 1 {
		t.Fatalf("S3 orphan objects deleted = %d, want 1", recovery.OrphanObjectsDeleted)
	}
	if _, err := s3Store.Stat(ctx, orphanDigest); model.Code(err) == "" && err == nil {
		t.Fatalf("orphan object still exists in S3")
	}
	if _, err := s3Store.Stat(ctx, digestBytes([]byte("main-content\n"))); err != nil {
		t.Fatalf("referenced object was deleted: %v", err)
	}

	// Quota enforcement and presigned PUT upload work through the same adapter.
	quota := int64(8)
	if _, err := s3Service.UpdateProjectStorageQuota(ctx, fx.user, "work", &quota, apiMeta()); err != nil {
		t.Fatalf("set quota: %v", err)
	}
	content := []byte("direct s3 upload content")
	digest := digestBytes(content)
	if _, err := s3Service.CreateUploadTarget(ctx, owner, repo.ID, digest, int64(len(content))); model.Code(err) != "quota_exceeded" {
		t.Fatalf("quota upload target code = %q err=%v", model.Code(err), err)
	}
	larger := int64(1024)
	if _, err := s3Service.UpdateProjectStorageQuota(ctx, fx.user, "work", &larger, apiMeta()); err != nil {
		t.Fatalf("raise quota: %v", err)
	}
	target, err := s3Service.CreateUploadTarget(ctx, owner, repo.ID, digest, int64(len(content)))
	if err != nil {
		t.Fatalf("S3 CreateUploadTarget: %v", err)
	}
	if target.AlreadyPresent || !strings.HasPrefix(target.UploadURL, fake.URL()+"/pdm-objects/") ||
		!strings.Contains(target.UploadURL, "X-Amz-Signature=") {
		t.Fatalf("S3 upload target = %+v", target)
	}
	req, _ := http.NewRequest(http.MethodPut, target.UploadURL, bytes.NewReader(content))
	resp, err = fake.HTTP.Client().Do(req)
	if err != nil {
		t.Fatalf("PUT S3 upload URL: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT S3 upload URL status=%d", resp.StatusCode)
	}
	stored, err := s3Store.Read(ctx, digest)
	if err != nil || !bytes.Equal(stored, content) {
		t.Fatalf("stored S3 upload = %q err=%v", stored, err)
	}
	again, err := s3Service.CreateUploadTarget(ctx, owner, repo.ID, digest, int64(len(content)))
	if err != nil || !again.AlreadyPresent {
		t.Fatalf("second S3 upload target = %+v err=%v", again, err)
	}
}
