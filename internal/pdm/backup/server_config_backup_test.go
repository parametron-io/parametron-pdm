package backup_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
)

func backupTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buffer.Bytes()
}

func quietServerLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 100}))
}

func TestBackupRestoreServerConfigAndOldBackupShape(t *testing.T) {
	ctx := context.Background()
	fx := newRichFixture(t)

	// A backup made before server-config exists has the pre-change manifest shape.
	oldBackupDir := filepath.Join(t.TempDir(), "old-backup")
	oldCreated, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: oldBackupDir})
	if err != nil {
		t.Fatalf("old backup.Create: %v", err)
	}
	if oldCreated.Manifest.ServerConfig != nil {
		t.Fatalf("old backup unexpectedly lists server_config: %+v", oldCreated.Manifest.ServerConfig)
	}
	oldManifestRaw, err := os.ReadFile(filepath.Join(oldBackupDir, backup.ManifestFile))
	if err != nil {
		t.Fatalf("read old manifest: %v", err)
	}
	if strings.Contains(string(oldManifestRaw), "server_config") {
		t.Fatalf("manifest without server config must omit the field: %s", oldManifestRaw)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: oldBackupDir}); err != nil {
		t.Fatalf("old backup verify: %v", err)
	}
	oldRestoreDir := filepath.Join(t.TempDir(), "old-restored")
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: oldBackupDir, DataDir: oldRestoreDir}); err != nil {
		t.Fatalf("old backup restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(oldRestoreDir, serverconfig.RepoDirName)); !os.IsNotExist(err) {
		t.Fatalf("old backup restore created server-config.git: %v", err)
	}

	// Save settings and logo, then back up and restore to an empty server.
	pngBytes := backupTestPNG(t)
	manager := serverconfig.Load(ctx, fx.dataDir, quietServerLogger())
	actor := model.User{ID: 99, Username: "elif.kaya", Email: "elif@acme.example"}
	settings := serverconfig.Settings{
		Company: &serverconfig.Company{Name: "Acme Machinery", TimeZone: "Europe/Istanbul"},
		Defaults: serverconfig.Defaults{
			Project: serverconfig.ProjectDefaults{
				Approvals:       2,
				StorageLimitGB:  serverconfig.Limit{Set: true},
				MaxRepositories: serverconfig.Limit{Set: true, Value: int64PBackup(9)},
				Visibility:      model.VisibilityInternal,
				AskAgain:        boolPBackup(false),
			},
			User: serverconfig.UserDefaults{
				Role:              model.RoleManager,
				MaxProjects:       serverconfig.Limit{Set: true, Value: int64PBackup(7)},
				MinPasswordLength: intPBackup(15),
				SessionHours:      intPBackup(720),
			},
		},
	}
	if err := manager.Save(ctx, actor, settings, pngBytes); err != nil {
		t.Fatalf("serverconfig Save: %v", err)
	}

	backupDir := filepath.Join(t.TempDir(), "new-backup")
	created, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: backupDir})
	if err != nil {
		t.Fatalf("backup.Create: %v", err)
	}
	if created.Manifest.ServerConfig == nil || created.Manifest.ServerConfig.Path != "server-config.git" {
		t.Fatalf("manifest server_config = %+v", created.Manifest.ServerConfig)
	}
	if _, err := os.Stat(filepath.Join(backupDir, "server-config.git")); err != nil {
		t.Fatalf("backup missing server-config.git: %v", err)
	}
	verified, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir})
	if err != nil || !verified.Valid {
		t.Fatalf("backup.Verify = %+v err=%v", verified, err)
	}

	restoreDir := filepath.Join(t.TempDir(), "restored")
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: restoreDir}); err != nil {
		t.Fatalf("backup.Restore: %v", err)
	}
	restored := serverconfig.Load(ctx, restoreDir, quietServerLogger())
	got := restored.Settings()
	if got.Company == nil || got.Company.Name != "Acme Machinery" || got.Company.TimeZone != "Europe/Istanbul" || got.Defaults.Project.Approvals != 2 ||
		got.Defaults.Project.StorageLimitGB.Value != nil ||
		got.Defaults.Project.MaxRepositories.Value == nil || *got.Defaults.Project.MaxRepositories.Value != 9 ||
		got.Defaults.Project.Visibility != model.VisibilityInternal ||
		got.Defaults.Project.AskAgain == nil || *got.Defaults.Project.AskAgain ||
		got.Defaults.User.Role != model.RoleManager ||
		got.Defaults.User.MaxProjects.Value == nil || *got.Defaults.User.MaxProjects.Value != 7 ||
		got.Defaults.User.MinPasswordLength == nil || *got.Defaults.User.MinPasswordLength != 15 ||
		got.Defaults.User.SessionHours == nil || *got.Defaults.User.SessionHours != 720 {
		t.Fatalf("restored settings = %+v", got)
	}
	snapshot := restored.Snapshot()
	if !snapshot.HasLogo() || snapshot.LogoFilename != serverconfig.LogoPNGFile || snapshot.LogoContentType != "image/png" || !bytes.Equal(snapshot.Logo, pngBytes) {
		t.Fatalf("restored logo snapshot = %+v", snapshot)
	}

	// A backup that holds server-config.git without listing it must fail verify.
	if err := copyTreeForTest(filepath.Join(backupDir, "server-config.git"), filepath.Join(oldBackupDir, "server-config.git")); err != nil {
		t.Fatalf("copy server-config into old backup: %v", err)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: oldBackupDir}); model.Code(err) != "backup_integrity_failed" {
		t.Fatalf("verify unlisted server-config code = %q err=%v", model.Code(err), err)
	}

	// Listed server-config.git missing from backup must fail verify.
	missingDir := filepath.Join(t.TempDir(), "missing")
	if err := copyTreeForTest(backupDir, missingDir); err != nil {
		t.Fatalf("copy backup dir: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(missingDir, "server-config.git")); err != nil {
		t.Fatalf("remove server-config.git: %v", err)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: missingDir}); model.Code(err) != "backup_git_missing" {
		t.Fatalf("verify missing server-config code = %q err=%v", model.Code(err), err)
	}

	// Corrupt server-config inventory file must fail verify.
	corruptDir := filepath.Join(t.TempDir(), "corrupt")
	if err := copyTreeForTest(backupDir, corruptDir); err != nil {
		t.Fatalf("copy backup dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "server-config.git", "HEAD"), []byte("ref: refs/heads/other\n"), 0o644); err != nil {
		t.Fatalf("corrupt HEAD: %v", err)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: corruptDir}); err == nil {
		t.Fatal("verify corrupt server-config succeeded")
	}
}

type blockingObjectStore struct {
	objstore.Store
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingObjectStore) List(ctx context.Context) ([]objstore.Info, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return b.Store.List(ctx)
}

func TestBackupCreateHoldsSettingsLockForWholeBackupAndSaveIsBusy(t *testing.T) {
	ctx := context.Background()
	fx := newRichFixture(t)
	manager := serverconfig.Load(ctx, fx.dataDir, quietServerLogger())
	store := &blockingObjectStore{Store: fx.objects, entered: make(chan struct{}), release: make(chan struct{})}
	backupDir := filepath.Join(t.TempDir(), "backup")
	backupDone := make(chan error, 1)
	go func() {
		_, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: backupDir, Objects: store})
		backupDone <- err
	}()
	select {
	case <-store.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("backup did not reach object listing while holding settings lock")
	}
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 2
	start := time.Now()
	_, err := manager.UpdateSettings(ctx, fx.owner, manager.Snapshot().Revision, settings)
	elapsed := time.Since(start)
	if model.Code(err) != "settings_busy" {
		close(store.release)
		t.Fatalf("save during backup code = %q err=%v", model.Code(err), err)
	}
	if elapsed < 4*time.Second || elapsed > 8*time.Second {
		close(store.release)
		t.Fatalf("save during backup waited %v, want about 5s", elapsed)
	}
	if manager.Snapshot().Settings.Defaults.Project.Approvals != serverconfig.DefaultApprovals {
		close(store.release)
		t.Fatal("busy save changed in-memory settings")
	}
	close(store.release)
	select {
	case err := <-backupDone:
		if err != nil {
			t.Fatalf("backup after release: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("backup did not finish after release")
	}
	if _, err := os.Stat(filepath.Join(backupDir, backup.ManifestFile)); err != nil {
		t.Fatalf("backup manifest missing after completion: %v", err)
	}
}

func TestBackupIgnoresEmptyServerConfigDirectory(t *testing.T) {
	ctx := context.Background()
	fx := newRichFixture(t)
	emptyRepoDir := filepath.Join(fx.dataDir, serverconfig.RepoDirName)
	if err := os.MkdirAll(emptyRepoDir, 0o755); err != nil {
		t.Fatalf("create empty server-config dir: %v", err)
	}
	backupDir := filepath.Join(t.TempDir(), "backup")
	created, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: backupDir})
	if err != nil {
		t.Fatalf("backup.Create with empty server-config dir: %v", err)
	}
	if created.Manifest.ServerConfig != nil {
		t.Fatalf("empty server-config dir must count as no repository: %+v", created.Manifest.ServerConfig)
	}
	if _, err := os.Stat(filepath.Join(backupDir, serverconfig.RepoDirName)); !os.IsNotExist(err) {
		t.Fatalf("empty server-config dir was copied into backup: %v", err)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("verify backup with empty server-config source: %v", err)
	}
}

func int64PBackup(value int64) *int64 { return &value }
func intPBackup(value int) *int       { return &value }
func boolPBackup(value bool) *bool    { return &value }

func copyTreeForTest(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, relative)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}
