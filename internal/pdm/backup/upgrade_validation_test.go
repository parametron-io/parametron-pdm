package backup_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/keyring"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/storage"
)

func upgradeValidationRepoRoot(t *testing.T) string {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "internal", "pdm", "storage", "migrations")); err != nil {
		t.Fatalf("locate repository migrations from %s: %v", root, err)
	}
	return root
}

func applyUpgradeMigrationPrefix(t *testing.T, dataDir string, versions []string, count int) (*storage.DB, int64, int64) {
	t.Helper()
	ctx := context.Background()
	root := upgradeValidationRepoRoot(t)
	db, err := storage.Open(filepath.Join(dataDir, "pdm.db"))
	if err != nil {
		t.Fatalf("open legacy DB: %v", err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		db.Close()
		t.Fatalf("create legacy schema_migrations: %v", err)
	}
	for index := 0; index < count; index++ {
		version := versions[index]
		content, err := os.ReadFile(filepath.Join(root, "internal", "pdm", "storage", "migrations", version))
		if err != nil {
			db.Close()
			t.Fatalf("read migration %s: %v", version, err)
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			db.Close()
			t.Fatalf("begin migration %s: %v", version, err)
		}
		if _, err := tx.ExecContext(ctx, string(content)); err != nil {
			_ = tx.Rollback()
			db.Close()
			t.Fatalf("apply legacy migration %s: %v", version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			version, "2026-01-01T00:00:00Z"); err != nil {
			_ = tx.Rollback()
			db.Close()
			t.Fatalf("record legacy migration %s: %v", version, err)
		}
		if err := tx.Commit(); err != nil {
			db.Close()
			t.Fatalf("commit legacy migration %s: %v", version, err)
		}
	}
	userResult, err := db.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, created_at)
		 VALUES ('legacy-admin', 'legacy-admin@parametron.local', 'legacy-password-hash', 1, '2026-01-01T00:00:00Z')`)
	if err != nil {
		db.Close()
		t.Fatalf("seed legacy user: %v", err)
	}
	userID, _ := userResult.LastInsertId()
	projectResult, err := db.ExecContext(ctx,
		`INSERT INTO projects (slug, name, owner_id, visibility, storage_quota_bytes, created_at)
		 VALUES ('legacy-project', 'Legacy Project', ?, 'private', NULL, '2026-01-01T00:00:00Z')`, userID)
	if err != nil {
		db.Close()
		t.Fatalf("seed legacy project: %v", err)
	}
	projectID, _ := projectResult.LastInsertId()
	repoResult, err := db.ExecContext(ctx,
		`INSERT INTO repositories (project_id, slug, default_branch, visibility, is_config_repo, created_at)
		 VALUES (?, 'legacy-repo', 'main', 'private', 0, '2026-01-01T00:00:00Z')`, projectID)
	if err != nil {
		db.Close()
		t.Fatalf("seed legacy repository: %v", err)
	}
	repoID, _ := repoResult.LastInsertId()
	if _, err := db.ExecContext(ctx,
		`INSERT INTO audit_events (action, actor_id, scope_type, scope_id, origin, metadata_json, created_at)
		 VALUES ('project.created', ?, 'project', ?, 'api', '{"legacy":true}', '2026-01-01T00:00:00Z')`, userID, projectID); err != nil {
		db.Close()
		t.Fatalf("seed legacy audit event: %v", err)
	}
	return db, projectID, repoID
}

func assertUpgradeSchemaAndRows(t *testing.T, db *storage.DB, versions []string, projectID, repoID int64, expectLifecycleBackfill bool) {
	t.Helper()
	ctx := context.Background()
	var applied int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil || applied != len(versions) {
		t.Fatalf("schema_migrations count=%d want=%d err=%v", applied, len(versions), err)
	}
	var projectSlug, projectName, projectDescription string
	var projectArchived, projectDeleted *string
	if err := db.QueryRowContext(ctx, `SELECT slug, name, description, archived_at, deleted_at FROM projects WHERE id = ?`, projectID).
		Scan(&projectSlug, &projectName, &projectDescription, &projectArchived, &projectDeleted); err != nil {
		t.Fatalf("load migrated legacy project: %v", err)
	}
	if projectSlug != "legacy-project" || projectName != "Legacy Project" || projectDescription != "" ||
		projectArchived != nil || projectDeleted != nil {
		t.Fatalf("legacy project changed unexpectedly: slug=%q name=%q description=%q archived=%v deleted=%v",
			projectSlug, projectName, projectDescription, projectArchived, projectDeleted)
	}
	var repoSlug, repoName, repoDescription string
	var repoArchived, repoDeleted, forkSourceDeleted *string
	if err := db.QueryRowContext(ctx, `SELECT slug, name, description, archived_at, deleted_at, forked_from_source_deleted_at FROM repositories WHERE id = ?`, repoID).
		Scan(&repoSlug, &repoName, &repoDescription, &repoArchived, &repoDeleted, &forkSourceDeleted); err != nil {
		t.Fatalf("load migrated legacy repository: %v", err)
	}
	if repoSlug != "legacy-repo" || (expectLifecycleBackfill && repoName != "legacy-repo") || repoDescription != "" ||
		repoArchived != nil || repoDeleted != nil || forkSourceDeleted != nil {
		t.Fatalf("legacy repository lifecycle defaults unexpected (backfill=%v): slug=%q name=%q description=%q archived=%v deleted=%v forkDeleted=%v",
			expectLifecycleBackfill, repoSlug, repoName, repoDescription, repoArchived, repoDeleted, forkSourceDeleted)
	}
	var auditCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'project.created' AND metadata_json LIKE '%legacy%'`).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("legacy audit event count=%d err=%v", auditCount, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE audit_events SET action = 'tampered'`); err == nil {
		t.Fatal("migrated audit_events lost append-only enforcement")
	}
	rows, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatalf("foreign_key_check: %v", err)
	}
	defer rows.Close()
	if rows.Next() {
		t.Fatal("foreign_key_check reported orphan rows after migration")
	}
	for _, table := range []string{"work_item_attachments", "work_item_review_requests", "work_item_review_request_dismissals", "merge_intents", "user_sessions", "user_api_tokens", "bootstrap_credentials", "runner_credentials", "storage_quota_reservations"} {
		var name string
		if err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&name); err != nil {
			t.Fatalf("expected current table %s after migration: %v", table, err)
		}
	}
}

func TestUpgradeBackupKeyRotationValidation(t *testing.T) {
	if strings.TrimSpace(os.Getenv("PARAMETRON_UPGRADE_VALIDATION")) != "1" {
		t.Skip("upgrade/backup/key-rotation validation skipped by default; set PARAMETRON_UPGRADE_VALIDATION=1 (or run scripts/run_production_validation.py) to enable it")
	}
	versions, err := storage.ExpectedMigrationVersions()
	if err != nil || len(versions) < 2 {
		t.Fatalf("ExpectedMigrationVersions = %v err=%v", versions, err)
	}
	migrationPrefixCount := func(prefix string) int {
		for index, version := range versions {
			if strings.HasPrefix(version, prefix+"_") {
				return index + 1
			}
		}
		t.Fatalf("migration prefix %s not found in %v", prefix, versions)
		return 0
	}

	t.Run("legacy_0001_to_current_schema", func(t *testing.T) {
		dataDir := t.TempDir()
		db, projectID, repoID := applyUpgradeMigrationPrefix(t, dataDir, versions, 1)
		defer db.Close()
		if err := db.Migrate(context.Background()); err != nil {
			t.Fatalf("Migrate legacy 0001 DB: %v", err)
		}
		assertUpgradeSchemaAndRows(t, db, versions, projectID, repoID, true)
	})

	t.Run("legacy_0018_to_current_schema", func(t *testing.T) {
		dataDir := t.TempDir()
		db, projectID, repoID := applyUpgradeMigrationPrefix(t, dataDir, versions, migrationPrefixCount("0018"))
		defer db.Close()
		if err := db.Migrate(context.Background()); err != nil {
			t.Fatalf("Migrate legacy 0018 DB: %v", err)
		}
		assertUpgradeSchemaAndRows(t, db, versions, projectID, repoID, true)
	})

	t.Run("legacy_0019_to_current_schema", func(t *testing.T) {
		dataDir := t.TempDir()
		db, projectID, repoID := applyUpgradeMigrationPrefix(t, dataDir, versions, migrationPrefixCount("0019"))
		defer db.Close()
		if err := db.Migrate(context.Background()); err != nil {
			t.Fatalf("Migrate legacy 0019 DB: %v", err)
		}
		assertUpgradeSchemaAndRows(t, db, versions, projectID, repoID, false)
	})

	t.Run("legacy_0020_to_current_schema", func(t *testing.T) {
		dataDir := t.TempDir()
		db, projectID, repoID := applyUpgradeMigrationPrefix(t, dataDir, versions, migrationPrefixCount("0020"))
		defer db.Close()
		if err := db.Migrate(context.Background()); err != nil {
			t.Fatalf("Migrate legacy 0020 DB: %v", err)
		}
		assertUpgradeSchemaAndRows(t, db, versions, projectID, repoID, false)
	})

	t.Run("upgrade_backup_restore_key_rotation", func(t *testing.T) {
		ctx := context.Background()
		dataDir := t.TempDir()
		db, projectID, repoID := applyUpgradeMigrationPrefix(t, dataDir, versions, 1)
		notificationKeyPath := filepath.Join(dataDir, "notification.key")
		presignKeyPath := filepath.Join(dataDir, "presign.key")
		if err := os.WriteFile(notificationKeyPath, []byte(strings.Repeat("ab", 32)+"\n"), 0o600); err != nil {
			t.Fatalf("write legacy notification key: %v", err)
		}
		if err := os.WriteFile(presignKeyPath, []byte(strings.Repeat("cd", 32)+"\n"), 0o600); err != nil {
			t.Fatalf("write legacy presign key: %v", err)
		}
		legacyKeyring, err := keyring.LoadExisting(notificationKeyPath)
		if err != nil || legacyKeyring.CurrentID() != keyring.LegacyID || legacyKeyring.KeyCount() != 1 {
			t.Fatalf("legacy notification keyring = %+v err=%v", legacyKeyring, err)
		}
		legacyCiphertext, err := legacyKeyring.Encrypt("legacy-endpoint-config")
		if err != nil || !strings.HasPrefix(legacyCiphertext, "v1:") {
			t.Fatalf("legacy encrypt = %q err=%v", legacyCiphertext, err)
		}
		// Current backup contract requires exact current schema: refuse the
		// un-migrated legacy snapshot explicitly, then migrate and back it up.
		preMigrationBackup := filepath.Join(t.TempDir(), "pre-migration-backup")
		_, backupErr := backup.Create(ctx, backup.CreateOptions{DataDir: dataDir, BackupDir: preMigrationBackup})
		if model.Code(backupErr) != "backup_integrity_failed" || !strings.Contains(backupErr.Error(), "migration") {
			t.Fatalf("pre-migration backup error = %v code=%q want backup_integrity_failed migration mismatch", backupErr, model.Code(backupErr))
		}
		if _, statErr := os.Stat(preMigrationBackup); !os.IsNotExist(statErr) {
			t.Fatalf("failed pre-migration backup left destination: %v", statErr)
		}
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("Migrate legacy upgraded snapshot: %v", err)
		}
		assertUpgradeSchemaAndRows(t, db, versions, projectID, repoID, true)

		rotation, err := keyring.RotateFile(notificationKeyPath, time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC), "notification")
		if err != nil || rotation.KeyCount != 2 || rotation.PreviousKeyID != keyring.LegacyID || rotation.CurrentKeyID == keyring.LegacyID {
			t.Fatalf("rotate legacy notification key = %+v err=%v", rotation, err)
		}
		rotatedKeyring, err := keyring.LoadExisting(notificationKeyPath)
		if err != nil || rotatedKeyring.CurrentID() != rotation.CurrentKeyID || rotatedKeyring.KeyCount() != 2 {
			t.Fatalf("load rotated notification keyring = %+v err=%v", rotatedKeyring, err)
		}
		if decryptLegacy, err := rotatedKeyring.Decrypt(legacyCiphertext); err != nil || decryptLegacy != "legacy-endpoint-config" {
			t.Fatalf("rotated keyring failed to decrypt legacy v1 value: %q err=%v", decryptLegacy, err)
		}
		newCiphertext, err := rotatedKeyring.Encrypt("rotated-endpoint-config")
		if err != nil || !strings.HasPrefix(newCiphertext, "v2:"+rotation.CurrentKeyID+":") {
			t.Fatalf("rotated encrypt = %q err=%v", newCiphertext, err)
		}
		if decryptNew, err := rotatedKeyring.Decrypt(newCiphertext); err != nil || decryptNew != "rotated-endpoint-config" {
			t.Fatalf("rotated keyring decrypt new value = %q err=%v", decryptNew, err)
		}
		presignRotation, err := keyring.RotateFile(presignKeyPath, time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC), "presign")
		if err != nil || presignRotation.KeyCount != 2 {
			t.Fatalf("rotate legacy presign key = %+v err=%v", presignRotation, err)
		}
		if _, err := db.ExecContext(ctx,
			`INSERT INTO webhook_endpoints (project_id, slug, target_type, url_or_config_encrypted, secret_encrypted, is_enabled, created_at, updated_at)
			 VALUES (?, 'legacy-hook', 'webhook', ?, '', 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
			projectID, legacyCiphertext); err != nil {
			t.Fatalf("insert legacy encrypted endpoint: %v", err)
		}
		if _, err := db.ExecContext(ctx,
			`INSERT INTO webhook_endpoints (project_id, slug, target_type, url_or_config_encrypted, secret_encrypted, is_enabled, created_at, updated_at)
			 VALUES (?, 'rotated-hook', 'webhook', ?, '', 1, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
			projectID, newCiphertext); err != nil {
			t.Fatalf("insert rotated encrypted endpoint: %v", err)
		}
		repoPath, err := gitstore.InitBare(ctx, filepath.Join(dataDir, "git"), repoID, "main")
		if err != nil {
			t.Fatalf("init legacy bare git repo: %v", err)
		}
		seedContent := []byte("{\"version\":\"1.0\"}\n")
		commit, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
			RepoDir: repoPath, IdempotencyKey: "legacy-upgrade-seed", Message: "legacy upgrade seed",
			AuthorDate: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Changes:    []gitstore.CommitChange{{Path: "prm.project.json", Action: "add", Content: seedContent, SHA256: testDigest(seedContent)}},
		})
		if err != nil {
			t.Fatalf("build legacy git commit: %v", err)
		}
		if err := gitstore.UpdateRefCAS(ctx, repoPath, "main", commit, ""); err != nil {
			t.Fatalf("update legacy git ref: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close migrated DB before backup: %v", err)
		}

		backupDir := filepath.Join(t.TempDir(), "upgraded-backup")
		created, err := backup.Create(ctx, backup.CreateOptions{DataDir: dataDir, BackupDir: backupDir})
		if err != nil {
			t.Fatalf("backup upgraded legacy snapshot: %v", err)
		}
		if len(created.Manifest.Keys) != 2 || len(created.Manifest.Repositories) != 1 {
			t.Fatalf("upgraded backup manifest keys=%d repos=%d", len(created.Manifest.Keys), len(created.Manifest.Repositories))
		}
		verified, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir})
		if err != nil || !verified.Valid {
			t.Fatalf("verify upgraded backup = %+v err=%v", verified, err)
		}
		restoreDir := filepath.Join(t.TempDir(), "upgraded-restore")
		if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: restoreDir}); err != nil {
			t.Fatalf("restore upgraded backup with current code: %v", err)
		}
		restoredDB, err := storage.OpenReadOnly(filepath.Join(restoreDir, "pdm.db"))
		if err != nil {
			t.Fatalf("open restored upgraded DB: %v", err)
		}
		defer restoredDB.Close()
		assertUpgradeSchemaAndRows(t, restoredDB, versions, projectID, repoID, true)
		var restoredLegacyCipher, restoredRotatedCipher string
		if err := restoredDB.QueryRowContext(ctx, `SELECT url_or_config_encrypted FROM webhook_endpoints WHERE slug = 'legacy-hook'`).Scan(&restoredLegacyCipher); err != nil {
			t.Fatalf("load restored legacy ciphertext: %v", err)
		}
		if err := restoredDB.QueryRowContext(ctx, `SELECT url_or_config_encrypted FROM webhook_endpoints WHERE slug = 'rotated-hook'`).Scan(&restoredRotatedCipher); err != nil {
			t.Fatalf("load restored rotated ciphertext: %v", err)
		}
		restoredKeyring, err := keyring.LoadExisting(filepath.Join(restoreDir, "notification.key"))
		if err != nil || restoredKeyring.CurrentID() != rotation.CurrentKeyID || restoredKeyring.KeyCount() != 2 {
			t.Fatalf("restored notification keyring = %+v err=%v", restoredKeyring, err)
		}
		if plaintext, err := restoredKeyring.Decrypt(restoredLegacyCipher); err != nil || plaintext != "legacy-endpoint-config" {
			t.Fatalf("restored keyring decrypt legacy ciphertext = %q err=%v", plaintext, err)
		}
		if plaintext, err := restoredKeyring.Decrypt(restoredRotatedCipher); err != nil || plaintext != "rotated-endpoint-config" {
			t.Fatalf("restored keyring decrypt rotated ciphertext = %q err=%v", plaintext, err)
		}
		restoredPresign, err := keyring.LoadExisting(filepath.Join(restoreDir, "presign.key"))
		if err != nil || restoredPresign.CurrentID() != presignRotation.CurrentKeyID || restoredPresign.KeyCount() != 2 {
			t.Fatalf("restored presign keyring = %+v err=%v", restoredPresign, err)
		}
		restoredRepoPath, err := gitstore.InitBare(ctx, filepath.Join(t.TempDir(), "unused"), repoID, "main")
		if err != nil {
			t.Fatalf("init scratch bare repo: %v", err)
		}
		_ = restoredRepoPath
		restoredBare := gitstore.BarePath(filepath.Join(restoreDir, "git"), repoID)
		if err := gitstore.FSCK(ctx, restoredBare); err != nil {
			t.Fatalf("restored upgraded git fsck: %v", err)
		}
		head, exists, err := gitstore.Head(ctx, restoredBare, "main")
		if err != nil || !exists || head != commit {
			t.Fatalf("restored upgraded git head=%q exists=%v err=%v want=%q", head, exists, err, commit)
		}
		var restoreAudits int
		if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'restore.completed'`).Scan(&restoreAudits); err != nil || restoreAudits != 1 {
			t.Fatalf("restored restore.completed audit=%d err=%v", restoreAudits, err)
		}
	})
}

func testDigest(content []byte) string {
	// Reuse backup_test helper digestBytesTest defined in backup_test.go.
	return digestBytesTest(content)
}
