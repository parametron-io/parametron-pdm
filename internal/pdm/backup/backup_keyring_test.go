package backup_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/keyring"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

type signatureCaptureTransport struct {
	mu       sync.Mutex
	requests []service.WebhookDeliveryRequest
}

func (c *signatureCaptureTransport) Deliver(ctx context.Context, request service.WebhookDeliveryRequest) (int, error) {
	c.mu.Lock()
	c.requests = append(c.requests, request)
	c.mu.Unlock()
	return 204, nil
}

func (c *signatureCaptureTransport) snapshot() []service.WebhookDeliveryRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]service.WebhookDeliveryRequest(nil), c.requests...)
}

func TestBackupRestoreWithRotatedKeyringsDecryptsOldAndNewValues(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	notificationKeyPath := filepath.Join(fx.dataDir, "notification.key")
	presignKeyPath := filepath.Join(fx.dataDir, "presign.key")
	// Fixture created backup-hook encrypted with legacy hex keys; rotate both
	// key files to JSON keyrings retaining the legacy key as previous.
	notificationRotation, err := keyring.RotateFile(notificationKeyPath, time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC), "notification")
	if err != nil {
		t.Fatalf("rotate notification key: %v", err)
	}
	presignRotation, err := keyring.RotateFile(presignKeyPath, time.Date(2026, 12, 27, 17, 0, 0, 0, time.UTC), "presign")
	if err != nil || presignRotation.KeyCount != 2 {
		t.Fatalf("rotate presign key = %+v err=%v", presignRotation, err)
	}
	rawNotification, err := keyring.LoadExisting(notificationKeyPath)
	if err != nil || rawNotification.CurrentID() != notificationRotation.CurrentKeyID {
		t.Fatalf("load rotated notification keyring = %+v err=%v", rawNotification, err)
	}
	rawPresign, err := keyring.LoadExisting(presignKeyPath)
	if err != nil {
		t.Fatalf("load rotated presign keyring: %v", err)
	}
	rotatedService := service.NewWithObjectURLSignerAndNotificationKeyring(
		store.New(fx.db), filepath.Join(fx.dataDir, "git"), fx.objects,
		objstore.NewPresignerFromKeyring(rawPresign, objstore.DefaultPresignTTL), nil, rawNotification)
	newEndpoint, err := rotatedService.CreateWebhookEndpoint(ctx, fx.owner, "project-a", service.CreateWebhookEndpointInput{
		Slug: "backup-hook-v2", TargetType: "webhook", Secret: "backup-v2-secret-value",
		Config: map[string]any{"url": "https://hooks.example.test/backup-v2"},
	}, backupMeta())
	if err != nil || newEndpoint.Slug != "backup-hook-v2" {
		t.Fatalf("create v2 endpoint after rotation = %+v err=%v", newEndpoint, err)
	}
	var v2Encrypted string
	if err := fx.db.QueryRowContext(ctx, `SELECT url_or_config_encrypted FROM webhook_endpoints WHERE slug = 'backup-hook-v2'`).Scan(&v2Encrypted); err != nil ||
		!strings.HasPrefix(v2Encrypted, "v2:"+notificationRotation.CurrentKeyID+":") {
		t.Fatalf("new endpoint encrypted value = %q err=%v", v2Encrypted, err)
	}

	backupActor, err := store.New(fx.db).EnsureBootstrapUser(ctx, "backup-actor", "backup-actor@parametron.local")
	if err != nil {
		t.Fatalf("create backup actor user: %v", err)
	}
	backupDir := filepath.Join(t.TempDir(), "rotated-backup")
	if _, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: backupDir}); err != nil {
		t.Fatalf("backup create rotated keys: %v", err)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("backup verify rotated keys: %v", err)
	}
	if _, err := os.Stat(filepath.Join(backupDir, "keys", "notification.key")); err != nil {
		t.Fatalf("backup missing rotated notification keyring: %v", err)
	}
	restoreDir := filepath.Join(t.TempDir(), "rotated-restore")
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: restoreDir}); err != nil {
		t.Fatalf("restore rotated keys: %v", err)
	}
	restoredNotificationKeyring, err := keyring.LoadOrCreate(filepath.Join(restoreDir, "notification.key"))
	if err != nil || restoredNotificationKeyring.CurrentID() != notificationRotation.CurrentKeyID || restoredNotificationKeyring.KeyCount() != 2 {
		t.Fatalf("load restored notification keyring = %+v err=%v", restoredNotificationKeyring, err)
	}
	restoredPresignKeyring, err := keyring.LoadOrCreate(filepath.Join(restoreDir, "presign.key"))
	if err != nil || restoredPresignKeyring.CurrentID() != presignRotation.CurrentKeyID {
		t.Fatalf("load restored presign keyring = %+v err=%v", restoredPresignKeyring, err)
	}
	restoredDB, err := storage.Open(filepath.Join(restoreDir, "pdm.db"))
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer restoredDB.Close()
	restoredObjects := objstore.NewLocal(filepath.Join(restoreDir, "objects"))
	restoredService := service.NewWithObjectURLSignerAndNotificationKeyring(
		store.New(restoredDB), filepath.Join(restoreDir, "git"), restoredObjects,
		objstore.NewPresignerFromKeyring(restoredPresignKeyring, objstore.DefaultPresignTTL), nil, restoredNotificationKeyring)
	for slug, wantURL := range map[string]string{
		"backup-hook":    "https://hooks.example.test/backup",
		"backup-hook-v2": "https://hooks.example.test/backup-v2",
	} {
		endpoint, err := restoredService.GetWebhookEndpoint(ctx, fx.owner, "project-a", slug)
		if err != nil || endpoint.Config["url"] != wantURL || !endpoint.HasSecret {
			t.Fatalf("restored endpoint %s = %+v err=%v", slug, endpoint, err)
		}
	}
	// Dispatch after restore proves both old legacy-key secret and new-key secret decrypt.
	if _, err := restoredDB.ExecContext(ctx, `DELETE FROM notification_deliveries`); err != nil {
		t.Fatalf("clear restored deliveries: %v", err)
	}
	if _, err := restoredDB.ExecContext(ctx, `DELETE FROM notification_outbox`); err != nil {
		t.Fatalf("clear restored outbox: %v", err)
	}
	if _, err := restoredService.ReplaceTeamMembers(ctx, fx.owner, "project-a", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{fx.owner.ID}}, backupMeta()); err != nil {
		t.Fatalf("assign restored mechanical team: %v", err)
	}
	transport := &signatureCaptureTransport{}
	restoredService.SetNotificationWebhookTransport(transport)
	t0 := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	// Use a real non-recipient actor so actor exclusion does not filter out the
	// restored mechanical team recipient; this test exercises keyring recovery.
	if err := restoredService.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: fx.project.ID, RepoID: fx.repo.ID, ActorID: backupActor.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "1", WorkItemNumber: 1, Summary: "after restore", Diff: map[string]any{"state": "open"},
	}, t0); err != nil {
		t.Fatalf("enqueue restored event: %v", err)
	}
	result, err := restoredService.DispatchNotifications(ctx, t0.Add(50*time.Second), 100)
	if err != nil {
		t.Fatalf("restored dispatch = %+v err=%v", result, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(transport.snapshot()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	requests := transport.snapshot()
	if len(requests) != 2 {
		t.Fatalf("restored dispatch = %+v err=%v transported=%d", result, err, len(requests))
	}
	matchedOld, matchedNew := 0, 0
	for _, request := range requests {
		timestampHeader := request.Headers["X-Parametron-Timestamp"]
		expected := func(secret string) string {
			mac := hmac.New(sha256.New, []byte(secret))
			_, _ = mac.Write([]byte(timestampHeader + "." + string(request.Body)))
			return "sha256=" + hex.EncodeToString(mac.Sum(nil))
		}
		if request.Headers["X-Parametron-Signature"] == expected("backup-secret-value") {
			matchedOld++
		}
		if request.Headers["X-Parametron-Signature"] == expected("backup-v2-secret-value") {
			matchedNew++
		}
	}
	if matchedOld != 1 || matchedNew != 1 {
		t.Fatalf("restored rotated secret signatures old=%d new=%d requests=%d", matchedOld, matchedNew, len(transport.requests))
	}
}
