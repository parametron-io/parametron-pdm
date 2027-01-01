package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func newAdminServerTestService(t *testing.T) (*Service, *storage.DB, string, model.User) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := storage.Open(filepath.Join(dir, "pdm.db"))
	if err != nil {
		t.Fatalf("open storage: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := store.New(db)
	user, err := st.EnsureBootstrapUser(ctx, "admin", "admin@example.test")
	if err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	objects := objstore.NewLocal(filepath.Join(dir, "objects"))
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	svc := New(st, filepath.Join(dir, "git"), objects, presigner)
	return svc, db, dir, user
}

func writeSMTPCA(t *testing.T, pemBytes []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	return path
}

func TestServerEmailStatusesChecksTestsAndSecretSafety(t *testing.T) {
	ctx := context.Background()
	svc, db, _, admin := newAdminServerTestService(t)
	meta := RequestMeta{Origin: audit.OriginAPI, IPAddress: "127.0.0.1"}

	status := svc.GetAdminServerStatus(ctx)
	if status.Email.Status != "not_set_up" || status.Email.Host != "" || status.Email.Port != 0 ||
		status.Email.Encryption != "none" || status.Email.CheckedAt != nil || status.Email.Error != nil {
		t.Fatalf("email not set up status = %+v", status.Email)
	}
	if _, err := svc.TestAdminServerEmail(ctx, admin, "to@example.test", meta); model.Code(err) != "email_not_set_up" {
		t.Fatalf("email/test without setup code=%q err=%v", model.Code(err), err)
	}

	// STARTTLS success: check connects and signs in without sending.
	server := startFakeSMTP(t, true, false)
	caPath := writeSMTPCA(t, server.certPEM)
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{SMTPCAFile: caPath, SMTPTimeout: 2 * time.Second}); err != nil {
		t.Fatalf("ConfigureNotificationDelivery: %v", err)
	}
	secretPassword := "super-secret-smtp-password"
	svc.ConfigureServerEmail(ServerEmailConfig{
		Host: "127.0.0.1", Port: server.port, From: "pdm@example.test",
		Username: "pdm", Password: secretPassword, UseTLS: true,
	})
	status = svc.GetAdminServerStatus(ctx)
	if status.Email.Status != "not_checked" || status.Email.Encryption != "starttls" ||
		!status.Email.UsernameSet || !status.Email.PasswordSet || status.Email.CheckedAt != nil {
		t.Fatalf("email unchecked status = %+v", status.Email)
	}
	if err := svc.CheckServerEmail(ctx); err != nil {
		t.Fatalf("CheckServerEmail success: %v", err)
	}
	status = svc.GetAdminServerStatus(ctx)
	if status.Email.Status != "working" || status.Email.Encryption != "starttls" ||
		status.Email.CheckedAt == nil || status.Email.LastSentAt != nil || status.Email.Error != nil {
		t.Fatalf("email checked status = %+v", status.Email)
	}
	server.mu.Lock()
	messageCount := len(server.messages)
	server.mu.Unlock()
	if messageCount != 0 {
		t.Fatalf("email check must not send, sent=%d", messageCount)
	}

	result, err := svc.TestAdminServerEmail(ctx, admin, "to@example.test", meta)
	if err != nil || !result.OK || result.DurationMS == nil || result.Error != nil {
		t.Fatalf("email test success result=%+v err=%v", result, err)
	}
	status = svc.GetAdminServerStatus(ctx)
	if status.Email.Status != "working" || status.Email.LastSentAt == nil || status.Email.CheckedAt == nil {
		t.Fatalf("email after send test = %+v", status.Email)
	}
	server.mu.Lock()
	if len(server.messages) != 1 || !strings.Contains(server.messages[0], serverEmailTestSubject) {
		t.Fatalf("email test messages = %+v", server.messages)
	}
	server.mu.Unlock()
	var auditActor int64
	var auditMetadata string
	if err := storeAuditQuery(db, "server.email_tested", &auditActor, &auditMetadata); err != nil {
		t.Fatalf("email test audit: %v", err)
	}
	if auditActor != admin.ID || strings.Contains(auditMetadata, secretPassword) {
		t.Fatalf("email test audit actor=%d metadata=%s", auditActor, auditMetadata)
	}

	// Refused password: safe classification, no server text or secret leak.
	refuseServer := startFakeSMTP(t, true, false)
	refuseServer.rejectAuth = true
	refuseServer.authMessage = "5.7.8 invalid password " + secretPassword + " server-text-marker"
	refuseCA := writeSMTPCA(t, refuseServer.certPEM)
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{SMTPCAFile: refuseCA, SMTPTimeout: 2 * time.Second}); err != nil {
		t.Fatalf("ConfigureNotificationDelivery refuse: %v", err)
	}
	svc.ConfigureServerEmail(ServerEmailConfig{
		Host: "127.0.0.1", Port: refuseServer.port, From: "pdm@example.test",
		Username: "pdm", Password: secretPassword, UseTLS: true,
	})
	err = svc.CheckServerEmail(ctx)
	if model.Code(err) != "smtp_auth_failed" {
		t.Fatalf("auth refusal code=%q err=%v", model.Code(err), err)
	}
	status = svc.GetAdminServerStatus(ctx)
	if status.Email.Status != "not_working" || status.Email.Error == nil || status.Email.Error.Code != "smtp_auth_failed" {
		t.Fatalf("auth refusal status = %+v", status.Email)
	}
	encoded, _ := json.Marshal(status)
	for _, forbidden := range []string{secretPassword, "server-text-marker", "5.7.8 invalid password"} {
		if strings.Contains(string(encoded), forbidden) || strings.Contains(status.Email.Error.Message, forbidden) {
			t.Fatalf("auth refusal leaked %q: %s", forbidden, encoded)
		}
	}
	result, err = svc.TestAdminServerEmail(ctx, admin, "to@example.test", meta)
	if err != nil || result.OK || result.Error == nil || result.Error.Code != "smtp_auth_failed" {
		t.Fatalf("email test refusal result=%+v err=%v", result, err)
	}
	encodedResult, _ := json.Marshal(result)
	if strings.Contains(string(encodedResult), secretPassword) || strings.Contains(string(encodedResult), "server-text-marker") {
		t.Fatalf("email test refusal leaked secret/server text: %s", encodedResult)
	}
	if err := storeAuditQuery(db, "server.email_tested", &auditActor, &auditMetadata); err != nil {
		t.Fatalf("email refusal audit: %v", err)
	}
	if strings.Contains(auditMetadata, secretPassword) || strings.Contains(auditMetadata, "server-text-marker") {
		t.Fatalf("email refusal audit leaked secret/server text: %s", auditMetadata)
	}

	// Server without STARTTLS fails deterministically when TLS is required.
	noTLS := startFakeSMTP(t, false, false)
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{SMTPTimeout: 2 * time.Second}); err != nil {
		t.Fatalf("ConfigureNotificationDelivery noTLS: %v", err)
	}
	svc.ConfigureServerEmail(ServerEmailConfig{
		Host: "127.0.0.1", Port: noTLS.port, From: "pdm@example.test", Username: "pdm", Password: secretPassword, UseTLS: true,
	})
	if err := svc.CheckServerEmail(ctx); model.Code(err) != "smtp_tls_required" {
		t.Fatalf("no STARTTLS code=%q err=%v", model.Code(err), err)
	}
	status = svc.GetAdminServerStatus(ctx)
	if status.Email.Status != "not_working" || status.Email.Error == nil || status.Email.Error.Code != "smtp_tls_required" {
		t.Fatalf("no TLS status = %+v", status.Email)
	}

	// Explicit insecure policy enables encryption none.
	insecureServer := startFakeSMTP(t, false, false)
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{SMTPAllowInsecure: true, SMTPTimeout: 2 * time.Second}); err != nil {
		t.Fatalf("ConfigureNotificationDelivery insecure: %v", err)
	}
	svc.ConfigureServerEmail(ServerEmailConfig{
		Host: "127.0.0.1", Port: insecureServer.port, From: "pdm@example.test", Username: "pdm", Password: secretPassword, UseTLS: false,
	})
	if err := svc.CheckServerEmail(ctx); err != nil {
		t.Fatalf("CheckServerEmail insecure: %v", err)
	}
	status = svc.GetAdminServerStatus(ctx)
	if status.Email.Status != "working" || status.Email.Encryption != "none" {
		t.Fatalf("insecure status = %+v", status.Email)
	}

	// Silent server times out deterministically.
	silent := startFakeSMTP(t, true, true)
	if err := svc.ConfigureNotificationDelivery(NotificationDeliveryPolicy{SMTPTimeout: 50 * time.Millisecond}); err != nil {
		t.Fatalf("ConfigureNotificationDelivery silent: %v", err)
	}
	svc.ConfigureServerEmail(ServerEmailConfig{
		Host: "127.0.0.1", Port: silent.port, From: "pdm@example.test", UseTLS: true,
	})
	start := time.Now()
	if err := svc.CheckServerEmail(ctx); model.Code(err) != "smtp_timeout" {
		t.Fatalf("silent email code=%q err=%v", model.Code(err), err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("silent email check took too long: %v", time.Since(start))
	}
	status = svc.GetAdminServerStatus(ctx)
	if status.Email.Status != "not_working" || status.Email.Error == nil || status.Email.Error.Code != "smtp_timeout" {
		t.Fatalf("silent status = %+v", status.Email)
	}
}

type blockingEmailTransport struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingEmailTransport) Send(ctx context.Context, message EmailMessage) error {
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestAdminServerTestsConflictsAndStatusSafety(t *testing.T) {
	ctx := context.Background()
	svc, _, _, admin := newAdminServerTestService(t)
	meta := RequestMeta{Origin: audit.OriginAPI, IPAddress: "127.0.0.1"}
	svc.ConfigureServerEmail(ServerEmailConfig{Host: "smtp.example.test", Port: 587, From: "pdm@example.test", UseTLS: true})
	transport := &blockingEmailTransport{started: make(chan struct{}), release: make(chan struct{})}
	svc.SetNotificationEmailTransport(transport)

	firstDone := make(chan struct {
		result model.AdminServerTestResult
		err    error
	}, 1)
	go func() {
		result, err := svc.TestAdminServerEmail(ctx, admin, "to@example.test", meta)
		firstDone <- struct {
			result model.AdminServerTestResult
			err    error
		}{result, err}
	}()
	select {
	case <-transport.started:
	case <-time.After(time.Second):
		t.Fatal("email test did not start")
	}
	if _, err := svc.TestAdminServerEmail(ctx, admin, "to@example.test", meta); model.Code(err) != "test_running" {
		t.Fatalf("concurrent email test code=%q err=%v", model.Code(err), err)
	}
	close(transport.release)
	first := <-firstDone
	if first.err != nil || !first.result.OK {
		t.Fatalf("first email test = %+v err=%v", first.result, first.err)
	}

	// Storage test conflict and success.
	svc2, _, _, admin2 := newAdminServerTestService(t)
	local := objstore.NewLocal(filepath.Join(t.TempDir(), "objects"))
	blocking := &blockingDeleteStore{Local: local, entered: make(chan struct{}), release: make(chan struct{})}
	svc2.objects = blocking
	storageDone := make(chan struct {
		result model.AdminServerTestResult
		err    error
	}, 1)
	go func() {
		result, err := svc2.TestAdminServerStorage(ctx, admin2, meta)
		storageDone <- struct {
			result model.AdminServerTestResult
			err    error
		}{result, err}
	}()
	select {
	case <-blocking.entered:
	case <-time.After(time.Second):
		t.Fatal("storage test did not start")
	}
	if _, err := svc2.TestAdminServerStorage(ctx, admin2, meta); model.Code(err) != "test_running" {
		t.Fatalf("concurrent storage test code=%q err=%v", model.Code(err), err)
	}
	close(blocking.release)
	storageFirst := <-storageDone
	if storageFirst.err != nil || !storageFirst.result.OK || storageFirst.result.DurationMS == nil {
		t.Fatalf("first storage test = %+v err=%v", storageFirst.result, storageFirst.err)
	}
	status := svc2.GetAdminServerStatus(ctx)
	if status.Storage.Status != "working" || status.Storage.CheckedAt == nil || status.Storage.Error != nil || status.Storage.Type != "local" ||
		status.Storage.Address != nil || status.Storage.Bucket != nil || status.Storage.AccessKeySet {
		t.Fatalf("storage status = %+v", status.Storage)
	}
	listed, err := local.List(ctx)
	if err != nil || len(listed) != 0 {
		t.Fatalf("storage test object listed = %+v err=%v", listed, err)
	}
	if _, err := local.ReadAdminStorageTestObject(ctx); !errors.Is(err, objstore.ErrObjectNotFound) {
		t.Fatalf("storage test object left behind: %v", err)
	}
}

type blockingDeleteStore struct {
	*objstore.Local
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingDeleteStore) DeleteAdminStorageTestObject(ctx context.Context) error {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	return b.Local.DeleteAdminStorageTestObject(ctx)
}

type failingStore struct {
	*objstore.Local
	putErr error
}

func (f *failingStore) PutAdminStorageTestObject(ctx context.Context, data []byte) error {
	return f.putErr
}

func TestAdminServerStorageFailureStatusesAndCleanup(t *testing.T) {
	ctx := context.Background()
	svc, _, dir, admin := newAdminServerTestService(t)
	meta := RequestMeta{Origin: audit.OriginAPI, IPAddress: "127.0.0.1"}
	local := objstore.NewLocal(filepath.Join(dir, "objects"))
	svc.objects = &failingStore{Local: local, putErr: &os.PathError{Op: "write", Path: "objects", Err: syscall.ENOSPC}}
	result, err := svc.TestAdminServerStorage(ctx, admin, meta)
	if err != nil || result.OK || result.Error == nil || result.Error.Code != "storage_full" {
		t.Fatalf("full storage result=%+v err=%v", result, err)
	}
	status := svc.GetAdminServerStatus(ctx)
	if status.Storage.Status != "not_working" || status.Storage.Error == nil || status.Storage.Error.Code != "storage_full" {
		t.Fatalf("full storage status = %+v", status.Storage)
	}
	svc.objects = &failingStore{Local: local, putErr: &os.PathError{Op: "write", Path: "objects", Err: syscall.EROFS}}
	result, err = svc.TestAdminServerStorage(ctx, admin, meta)
	if err != nil || result.OK || result.Error == nil || result.Error.Code != "storage_read_only" {
		t.Fatalf("read-only storage result=%+v err=%v", result, err)
	}
	status = svc.GetAdminServerStatus(ctx)
	if status.Storage.Status != "not_working" || status.Storage.Error == nil || status.Storage.Error.Code != "storage_read_only" {
		t.Fatalf("read-only storage status = %+v", status.Storage)
	}

	// Leftover test object is outside hash listing and cleaned by cleanup and
	// by the storage check itself; recovery no longer performs that cleanup.
	local = objstore.NewLocal(filepath.Join(dir, "objects"))
	svc.objects = local
	if err := local.PutAdminStorageTestObject(ctx, []byte(objstore.ServerStorageTestContent)); err != nil {
		t.Fatalf("seed leftover test object: %v", err)
	}
	listed, err := local.List(ctx)
	if err != nil || len(listed) != 0 {
		t.Fatalf("reserved test object must not be listed: %+v err=%v", listed, err)
	}
	if err := svc.CleanupServerStorageTestObject(ctx); err != nil {
		t.Fatalf("CleanupServerStorageTestObject: %v", err)
	}
	if _, err := local.ReadAdminStorageTestObject(ctx); !errors.Is(err, objstore.ErrObjectNotFound) {
		t.Fatalf("leftover not cleaned: %v", err)
	}
	if err := local.PutAdminStorageTestObject(ctx, []byte(objstore.ServerStorageTestContent)); err != nil {
		t.Fatalf("seed leftover test object 2: %v", err)
	}
	if err := svc.CheckServerStorage(ctx); err != nil {
		t.Fatalf("CheckServerStorage cleanup: %v", err)
	}
	if _, err := local.ReadAdminStorageTestObject(ctx); !errors.Is(err, objstore.ErrObjectNotFound) {
		t.Fatalf("storage check did not clean leftover: %v", err)
	}
}

type errorEmailTransport struct {
	err error
}

func (e errorEmailTransport) Send(ctx context.Context, message EmailMessage) error {
	return e.err
}

func TestServerEmailRecipientRejectedKeepsWorkingAndRestoresLastSent(t *testing.T) {
	ctx := context.Background()
	svc, db, dir, admin := newAdminServerTestService(t)
	meta := RequestMeta{Origin: audit.OriginAPI, IPAddress: "127.0.0.1"}
	svc.ConfigureServerEmail(ServerEmailConfig{
		Host: "smtp.example.test", Port: 587, From: "pdm@example.test",
		Username: "pdm", Password: "smtp-secret", UseTLS: true,
	})
	svc.SetNotificationEmailTransport(&fakeServerEmailTransportForTest{})
	result, err := svc.TestAdminServerEmail(ctx, admin, "to@example.test", meta)
	if err != nil || !result.OK {
		t.Fatalf("initial email test result=%+v err=%v", result, err)
	}
	before := svc.GetAdminServerStatus(ctx).Email
	if before.Status != "working" || before.LastSentAt == nil {
		t.Fatalf("email after success = %+v", before)
	}
	oldLastSent := *before.LastSentAt

	svc.SetNotificationEmailTransport(errorEmailTransport{err: deliveryError("smtp_recipient_rejected", "email recipient was rejected")})
	result, err = svc.TestAdminServerEmail(ctx, admin, "bad@example.test", meta)
	if err != nil || result.OK || result.Error == nil || result.Error.Code != "smtp_recipient_rejected" {
		t.Fatalf("recipient rejected test result=%+v err=%v", result, err)
	}
	after := svc.GetAdminServerStatus(ctx).Email
	if after.Status != "working" || after.Error != nil || after.CheckedAt == nil ||
		after.LastSentAt == nil || *after.LastSentAt != oldLastSent {
		t.Fatalf("recipient rejected status = %+v", after)
	}

	// A fresh Service over the same database restores last_sent_at from the
	// last successful server.email_tested audit event.
	st2 := store.New(db)
	objects2 := objstore.NewLocal(filepath.Join(dir, "objects"))
	presigner2 := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	svc2 := New(st2, filepath.Join(dir, "git"), objects2, presigner2)
	restored := svc2.GetAdminServerStatus(ctx).Email
	if restored.Status != "not_set_up" || restored.LastSentAt == nil || *restored.LastSentAt != oldLastSent {
		t.Fatalf("restored last_sent status = %+v, want %s", restored, oldLastSent)
	}
}

type fakeServerEmailTransportForTest struct{}

func (fakeServerEmailTransportForTest) Send(ctx context.Context, message EmailMessage) error {
	return nil
}

func TestGetAdminServerStatusNeverWaitsForStorageOrMail(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := newAdminServerTestService(t)
	blocking := &blockingDeleteStore{
		Local:   objstore.NewLocal(filepath.Join(t.TempDir(), "objects")),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	svc.objects = blocking
	silent := startFakeSMTP(t, true, true)
	svc.ConfigureServerEmail(ServerEmailConfig{Host: "127.0.0.1", Port: silent.port, From: "pdm@example.test", UseTLS: true})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	start := time.Now()
	svc.StartAdminServerChecks(runCtx)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("StartAdminServerChecks blocked for %v", elapsed)
	}
	statusStart := time.Now()
	status := svc.GetAdminServerStatus(ctx)
	if elapsed := time.Since(statusStart); elapsed > 500*time.Millisecond {
		t.Fatalf("GetAdminServerStatus blocked for %v", elapsed)
	}
	if status.Storage.Status != "not_checked" && status.Storage.Status != "working" && status.Storage.Status != "not_working" {
		t.Fatalf("unexpected storage status = %+v", status.Storage)
	}
	if status.Email.Status != "not_checked" && status.Email.Status != "not_working" &&
		status.Email.Status != "working" && status.Email.Status != "not_set_up" {
		t.Fatalf("unexpected email status = %+v", status.Email)
	}
	cancel()
	close(blocking.release)
	<-svc.storageOpCh
	svc.storageOpCh <- struct{}{}
}

func storeAuditQuery(db *storage.DB, action string, actorID *int64, metadata *string) error {
	return db.QueryRowContext(context.Background(),
		`SELECT actor_id, COALESCE(metadata_json, '') FROM audit_events WHERE action = ? ORDER BY id DESC LIMIT 1`, action,
	).Scan(actorID, metadata)
}
