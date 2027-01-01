package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/storage"
)

const (
	defaultDatabasePath = "database/pdm.db"
)

var backupKeyNames = []string{"notification.key", "presign.key"}

// CreateOptions carries operator backup inputs.
type CreateOptions struct {
	DataDir   string
	BackupDir string
	Objects   objstore.Store
	Now       time.Time
}

// CreateResult describes a successful backup.
type CreateResult struct {
	BackupDir       string        `json:"backup_dir"`
	Manifest        Manifest      `json:"manifest"`
	BarrierDuration time.Duration `json:"-"`
}

// VerifyOptions carries operator backup verification inputs.
type VerifyOptions struct {
	BackupDir string
}

// VerifyResult describes a successful verification.
type VerifyResult struct {
	Valid    bool     `json:"valid"`
	Manifest Manifest `json:"manifest"`
}

// RestoreOptions carries operator restore inputs.
type RestoreOptions struct {
	BackupDir string
	DataDir   string
	Force     bool
	// ObjectStore optionally constructs the target ObjectStorage adapter for a
	// data directory. Nil uses the local filesystem adapter under objects/.
	ObjectStore func(dataDir string) objstore.Store
	Now         time.Time
}

// RestoreResult describes a successful restore.
type RestoreResult struct {
	DataDir  string   `json:"data_dir"`
	Manifest Manifest `json:"manifest"`
	Forced   bool     `json:"forced"`
	AuditLog string   `json:"audit_log,omitempty"`
}

type backupAuditRecord struct {
	Action          string `json:"action"`
	Code            string `json:"code,omitempty"`
	InventoryHash   string `json:"inventory_hash,omitempty"`
	DatabaseSHA     string `json:"database_sha256,omitempty"`
	ObjectCount     int    `json:"object_count,omitempty"`
	RepositoryCount int    `json:"repository_count,omitempty"`
	KeyCount        int    `json:"key_count,omitempty"`
	Forced          bool   `json:"forced,omitempty"`
	CreatedAt       string `json:"created_at"`
}

func appendAuditLine(path string, record backupAuditRecord) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("audit path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	if _, err := file.Write(append(data, '\n')); err != nil {
		return err
	}
	return file.Sync()
}

func createAuditSidecarPath(backupDir string) string {
	return backupDir + ".audit.jsonl"
}

func restoreAuditSidecarPath(targetDataDir string) string {
	return filepath.Join(filepath.Dir(targetDataDir), "."+filepath.Base(targetDataDir)+".restore-audit.jsonl")
}

func recordRestoreFailure(targetDataDir, backupDir string, inventoryHash string, forced bool, err error, now time.Time) string {
	if strings.TrimSpace(targetDataDir) == "" {
		return ""
	}
	path := restoreAuditSidecarPath(targetDataDir)
	record := backupAuditRecord{
		Action: "restore.failed", Code: model.Code(err), InventoryHash: inventoryHash,
		Forced: forced, CreatedAt: now.UTC().Format(time.RFC3339Nano),
	}
	if record.Code == "" {
		record.Code = "restore_failed"
	}
	if appendErr := appendAuditLine(path, record); appendErr != nil {
		return ""
	}
	return path
}

func appendRestoredDatabaseAudit(ctx context.Context, dbPath, inventoryHash, databaseSHA string, objectCount, repositoryCount int, forced bool, now time.Time) error {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout = 5000`); err != nil {
		return err
	}
	return audit.Record(ctx, db, audit.Event{
		Action:    "restore.completed",
		ScopeType: audit.ScopeSystem,
		Origin:    audit.OriginAPI,
		Metadata: map[string]any{
			"inventoryHash":   inventoryHash,
			"databaseSha256":  databaseSHA,
			"objectCount":     objectCount,
			"repositoryCount": repositoryCount,
			"forced":          forced,
			"formatVersion":   FormatVersion,
		},
		CreatedAt: now,
	})
}

func fileDigestAndSize(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hasher := sha256.New()
	written, err := io.Copy(hasher, file)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), written, nil
}

func copyFileWithDigest(ctx context.Context, src, dst, expectedSHA string, expectedSize int64, mode os.FileMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	source, err := os.Open(src)
	if err != nil {
		return err
	}
	defer source.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	target, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	hasher := sha256.New()
	written, copyErr := copyWithContext(ctx, io.MultiWriter(target, hasher), source)
	if copyErr == nil {
		copyErr = target.Sync()
	}
	closeErr := target.Close()
	if copyErr != nil {
		_ = os.Remove(dst)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(dst)
		return closeErr
	}
	if written != expectedSize || hex.EncodeToString(hasher.Sum(nil)) != expectedSHA {
		_ = os.Remove(dst)
		return errors.New("raw copy hash/size mismatch")
	}
	return nil
}

func verifyPayloadFile(baseDir, relativePath, expectedSHA string, expectedSize int64) error {
	path := filepath.Join(baseDir, filepath.FromSlash(relativePath))
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return os.ErrNotExist
		}
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != expectedSize {
		return errors.New("size/type mismatch")
	}
	sha, size, err := fileDigestAndSize(path)
	if err != nil {
		return err
	}
	if size != expectedSize || sha != expectedSHA {
		return errors.New("hash/size mismatch")
	}
	return nil
}

type sqliteRepositoryRow struct {
	ID            int64
	ProjectID     int64
	Slug          string
	DefaultBranch string
}

type sqliteObjectReference struct {
	Source    string
	SHA256    string
	SizeBytes int64
}

func verifySQLiteIntegrity(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return err
	}
	messages := make([]string, 0)
	for rows.Next() {
		var message string
		if err := rows.Scan(&message); err != nil {
			rows.Close()
			return err
		}
		messages = append(messages, message)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(messages) != 1 || !strings.EqualFold(strings.TrimSpace(messages[0]), "ok") {
		return fmt.Errorf("integrity_check failed: %s", strings.Join(messages, "; "))
	}
	fkRows, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	defer fkRows.Close()
	if fkRows.Next() {
		return errors.New("foreign_key_check reported violations")
	}
	return fkRows.Err()
}

func inventoryDatabase(ctx context.Context, dbPath, displayPath string, allowMigrationPrefix bool) (DatabaseInventory, []sqliteRepositoryRow, []sqliteObjectReference, error) {
	db, err := storage.OpenReadOnly(dbPath)
	if err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_database_corrupt", "database snapshot could not be opened", nil)
	}
	defer db.Close()
	if err := verifySQLiteIntegrity(ctx, db.DB); err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "database integrity check failed", map[string]any{"reason": "integrity_check"})
	}
	sha, size, err := fileDigestAndSize(dbPath)
	if err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_database_corrupt", "database snapshot could not be hashed", nil)
	}
	expectedMigrations, err := storage.ExpectedMigrationVersions()
	if err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_operation_failed", "load expected migrations failed", nil)
	}
	migrationRows, err := db.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version ASC`)
	if err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "schema_migrations could not be read", nil)
	}
	migrations := make([]string, 0)
	for migrationRows.Next() {
		var version string
		if err := migrationRows.Scan(&version); err != nil {
			migrationRows.Close()
			return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "schema_migrations scan failed", nil)
		}
		migrations = append(migrations, version)
	}
	migrationRows.Close()
	if len(migrations) > len(expectedMigrations) || (!allowMigrationPrefix && len(migrations) != len(expectedMigrations)) {
		return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "database schema migration count mismatch", map[string]any{
			"expected": len(expectedMigrations), "actual": len(migrations),
		})
	}
	for i := range migrations {
		if migrations[i] != expectedMigrations[i] {
			return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "database schema migration mismatch", map[string]any{
				"expected": expectedMigrations[i], "actual": migrations[i],
			})
		}
	}
	tableRows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name ASC`)
	if err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "database table list failed", nil)
	}
	tableNames := make([]string, 0)
	for tableRows.Next() {
		var name string
		if err := tableRows.Scan(&name); err != nil {
			tableRows.Close()
			return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "database table scan failed", nil)
		}
		tableNames = append(tableNames, name)
	}
	tableRows.Close()
	tables := make([]TableInventory, 0, len(tableNames))
	for _, name := range tableNames {
		quoted := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		var rows int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoted).Scan(&rows); err != nil {
			return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "database table count failed", map[string]any{"table": name})
		}
		tables = append(tables, TableInventory{Name: name, Rows: rows})
	}

	repoRows, err := db.QueryContext(ctx, `SELECT id, project_id, slug, default_branch FROM repositories ORDER BY id ASC`)
	if err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "repositories could not be read", nil)
	}
	repos := make([]sqliteRepositoryRow, 0)
	for repoRows.Next() {
		var repo sqliteRepositoryRow
		if err := repoRows.Scan(&repo.ID, &repo.ProjectID, &repo.Slug, &repo.DefaultBranch); err != nil {
			repoRows.Close()
			return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "repository scan failed", nil)
		}
		repos = append(repos, repo)
	}
	repoRows.Close()

	references := make([]sqliteObjectReference, 0)
	addReferenceQuery := func(source, query string) error {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			return backupError("backup_integrity_failed", "object reference query failed", map[string]any{"source": source})
		}
		defer rows.Close()
		for rows.Next() {
			var reference sqliteObjectReference
			reference.Source = source
			if err := rows.Scan(&reference.SHA256, &reference.SizeBytes); err != nil {
				return backupError("backup_integrity_failed", "object reference scan failed", map[string]any{"source": source})
			}
			references = append(references, reference)
		}
		return rows.Err()
	}
	for _, query := range []struct {
		source string
		sql    string
	}{
		{"lfs_objects", `SELECT sha256, size_bytes FROM lfs_objects ORDER BY id ASC`},
		{"artifacts", `SELECT sha256, size_bytes FROM artifacts ORDER BY id ASC`},
		{"record_packages.manifest", `SELECT manifest_sha256, length(CAST(manifest_json AS BLOB)) FROM record_packages ORDER BY id ASC`},
		{"normalized_records.payload", `SELECT payload_sha256, length(CAST(payload_json AS BLOB)) FROM normalized_records ORDER BY id ASC`},
		{"record_package_raw_evidence", `SELECT sha256, size_bytes FROM record_package_raw_evidence ORDER BY id ASC`},
		{"record_package_artifact_files", `SELECT sha256, size_bytes FROM record_package_artifact_files ORDER BY id ASC`},
		{"work_item_attachments", `SELECT sha256, size_bytes FROM work_item_attachments ORDER BY id ASC`},
	} {
		if err := addReferenceQuery(query.source, query.sql); err != nil {
			return DatabaseInventory{}, nil, nil, err
		}
	}
	var orphanLinks, orphanInputs int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM normalized_record_artifact_links l
		LEFT JOIN normalized_records r ON r.id = l.record_id
		LEFT JOIN artifacts a ON a.id = l.artifact_id
		WHERE r.id IS NULL OR a.id IS NULL`).Scan(&orphanLinks); err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "artifact links could not be checked", nil)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM normalized_record_inputs i
		LEFT JOIN normalized_records r ON r.id = i.record_id WHERE r.id IS NULL`).Scan(&orphanInputs); err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "record inputs could not be checked", nil)
	}
	if orphanLinks != 0 || orphanInputs != 0 {
		return DatabaseInventory{}, nil, nil, backupError("backup_integrity_failed", "normalized record links are inconsistent", map[string]any{
			"orphan_artifact_links": orphanLinks, "orphan_record_inputs": orphanInputs,
		})
	}
	return DatabaseInventory{
		Path: displayPath, SHA256: sha, SizeBytes: size,
		SchemaMigrations: migrations, Tables: tables,
	}, repos, references, nil
}

func validateObjectReferences(references []sqliteObjectReference, objects map[string]int64) error {
	for _, reference := range references {
		size, ok := objects[reference.SHA256]
		if !ok {
			return backupError("backup_integrity_failed", "database object reference is missing from backup inventory", map[string]any{
				"reference": reference.Source, "sha256": reference.SHA256,
			})
		}
		if reference.SizeBytes != size {
			return backupError("backup_integrity_failed", "database object reference size mismatch", map[string]any{
				"reference": reference.Source, "sha256": reference.SHA256,
				"expected": reference.SizeBytes, "actual": size,
			})
		}
	}
	return nil
}

func verifyManifestRepositories(repos []sqliteRepositoryRow, manifestRepositories []RepositoryInventory) error {
	if len(repos) != len(manifestRepositories) {
		return backupError("backup_integrity_failed", "manifest repository inventory does not match database", map[string]any{
			"database": len(repos), "manifest": len(manifestRepositories),
		})
	}
	for i := range repos {
		repo := repos[i]
		inventory := manifestRepositories[i]
		if repo.ID != inventory.ID || repo.ProjectID != inventory.ProjectID || repo.Slug != inventory.Slug ||
			repo.DefaultBranch != inventory.DefaultBranch {
			return backupError("backup_integrity_failed", "manifest repository entry does not match database", map[string]any{
				"repo_id": inventory.ID,
			})
		}
	}
	return nil
}

func copyRepositoryBare(ctx context.Context, sourceDir, backupDir, relativeRepoPath string, repoID int64) (RepositoryInventory, error) {
	details := map[string]any{"repo_id": repoID}
	refs, directories, files, err := copyBareRepository(ctx, sourceDir, backupDir, relativeRepoPath, details)
	if err != nil {
		return RepositoryInventory{}, err
	}
	return RepositoryInventory{
		ID: repoID, Path: relativeRepoPath, Refs: refs, Directories: directories, Files: files,
	}, nil
}

func copyBareRepository(ctx context.Context, sourceDir, backupDir, relativeRepoPath string, details map[string]any) ([]gitstore.GitRef, []string, []FileInventory, error) {
	withDetail := func(key string, value any) map[string]any {
		copied := make(map[string]any, len(details)+1)
		for k, v := range details {
			copied[k] = v
		}
		copied[key] = value
		return copied
	}
	info, err := os.Stat(sourceDir)
	if err != nil || !info.IsDir() {
		return nil, nil, nil, backupError("backup_git_missing", "source bare git repository is missing", details)
	}
	destRoot := filepath.Join(backupDir, filepath.FromSlash(relativeRepoPath))
	if err := os.MkdirAll(destRoot, 0o755); err != nil {
		return nil, nil, nil, backupError("backup_write_failed", "create backup git directory failed", details)
	}
	directories := make([]string, 0)
	files := make([]FileInventory, 0)
	err = filepath.WalkDir(sourceDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if path == sourceDir {
			return nil
		}
		relative, err := filepath.Rel(sourceDir, path)
		if err != nil {
			return err
		}
		relativeSlash := filepath.ToSlash(relative)
		if !validBackupRelativePath(relativeSlash, false) {
			return backupError("backup_invalid_source", "git repository contains unsafe path", withDetail("path", relativeSlash))
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return backupError("backup_invalid_source", "git repository contains symlink", withDetail("path", relativeSlash))
		}
		if shouldSkipRepoCopyName(entry.Name()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dest := filepath.Join(destRoot, relative)
		if entry.IsDir() {
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
			directories = append(directories, relativeSlash)
			return nil
		}
		if !entry.Type().IsRegular() {
			return backupError("backup_invalid_source", "git repository contains unsupported file type", withDetail("path", relativeSlash))
		}
		sourceInfo, err := entry.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		sourceFile, err := os.Open(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			sourceFile.Close()
			return err
		}
		targetFile, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			sourceFile.Close()
			return err
		}
		hasher := sha256.New()
		written, copyErr := copyWithContext(ctx, io.MultiWriter(targetFile, hasher), sourceFile)
		sourceFile.Close()
		if copyErr == nil {
			copyErr = targetFile.Sync()
		}
		closeErr := targetFile.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(dest)
			if copyErr == nil {
				copyErr = closeErr
			}
			if os.IsNotExist(copyErr) {
				return nil
			}
			return copyErr
		}
		if written != sourceInfo.Size() {
			return backupError("backup_invalid_source", "git file copy size mismatch", withDetail("path", relativeSlash))
		}
		files = append(files, FileInventory{Path: relativeSlash, SHA256: hex.EncodeToString(hasher.Sum(nil)), SizeBytes: written})
		return nil
	})
	if err != nil {
		return nil, nil, nil, wrapBackupError(err)
	}
	refs, err := gitstore.ListRefs(ctx, destRoot)
	if err != nil {
		return nil, nil, nil, backupError("backup_git_corrupt", "list copied git refs failed", details)
	}
	sort.Strings(directories)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return refs, directories, files, nil
}

func snapshotAndInventoryDatabase(ctx context.Context, dataDir, stagingDir string) (DatabaseInventory, []sqliteRepositoryRow, []sqliteObjectReference, error) {
	sourceDB := filepath.Join(dataDir, "pdm.db")
	info, err := os.Stat(sourceDB)
	if err != nil || !info.Mode().IsRegular() {
		return DatabaseInventory{}, nil, nil, backupError("backup_database_missing", "source database is missing", nil)
	}
	snapshotPath := filepath.Join(stagingDir, filepath.FromSlash(defaultDatabasePath))
	if err := os.MkdirAll(filepath.Dir(snapshotPath), 0o755); err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_write_failed", "create database backup directory failed", nil)
	}
	_ = os.Remove(snapshotPath)
	db, err := sql.Open("sqlite", sourceDB)
	if err != nil {
		return DatabaseInventory{}, nil, nil, backupError("backup_database_corrupt", "open source database failed", nil)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout = 5000`); err != nil {
		db.Close()
		return DatabaseInventory{}, nil, nil, backupError("backup_database_corrupt", "prepare source database failed", nil)
	}
	escaped := strings.ReplaceAll(snapshotPath, "'", "''")
	if _, err := db.ExecContext(ctx, `VACUUM INTO '`+escaped+`'`); err != nil {
		db.Close()
		return DatabaseInventory{}, nil, nil, backupError("backup_database_snapshot_failed", "consistent sqlite snapshot failed", nil)
	}
	db.Close()
	return inventoryDatabase(ctx, snapshotPath, defaultDatabasePath, false)
}

// Create creates a deterministic hybrid backup of SQLite, object storage, bare
// Git repositories, and optional local key files. The source data directory is
// not mutated; success/failure audit receipts are written to a sibling
// <backup-dir>.audit.jsonl file.
func Create(ctx context.Context, opts CreateOptions) (CreateResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	auditPath := ""
	finishFailure := func(err error) (CreateResult, error) {
		err = wrapBackupError(err)
		if auditPath != "" {
			_ = appendAuditLine(auditPath, backupAuditRecord{Action: "backup.failed", Code: model.Code(err), CreatedAt: now.UTC().Format(time.RFC3339Nano)})
		}
		return CreateResult{}, err
	}
	if strings.TrimSpace(opts.DataDir) == "" || strings.TrimSpace(opts.BackupDir) == "" {
		return finishFailure(backupError("backup_invalid_destination", "data directory and backup directory are required", nil))
	}
	dataDir, err := filepath.Abs(opts.DataDir)
	if err != nil {
		return finishFailure(backupError("backup_invalid_destination", "resolve data directory failed", nil))
	}
	backupDir, err := filepath.Abs(opts.BackupDir)
	if err != nil {
		return finishFailure(backupError("backup_invalid_destination", "resolve backup directory failed", nil))
	}
	auditPath = createAuditSidecarPath(backupDir)
	info, err := os.Stat(dataDir)
	if err != nil || !info.IsDir() {
		return finishFailure(backupError("backup_invalid_source", "source data directory is missing", nil))
	}
	if backupDir == dataDir || strings.HasPrefix(backupDir, dataDir+string(filepath.Separator)) ||
		strings.HasPrefix(dataDir, backupDir+string(filepath.Separator)) {
		return finishFailure(backupError("backup_invalid_destination", "backup directory must be outside the data directory", nil))
	}
	if existing, err := os.Stat(backupDir); err == nil {
		if !existing.IsDir() {
			return finishFailure(backupError("backup_invalid_destination", "backup destination exists and is not a directory", nil))
		}
		entries, readErr := os.ReadDir(backupDir)
		if readErr != nil {
			return finishFailure(backupError("backup_write_failed", "read backup destination failed", nil))
		}
		if len(entries) > 0 {
			return finishFailure(backupError("backup_exists", "backup destination is not empty", nil))
		}
	} else if !os.IsNotExist(err) {
		return finishFailure(backupError("backup_invalid_destination", "inspect backup destination failed", nil))
	}
	objects := opts.Objects
	if objects == nil {
		objects = objstore.NewLocal(filepath.Join(dataDir, "objects"))
	}
	releaseLock, err := serverconfig.AcquireLock(ctx, dataDir)
	if err != nil {
		return finishFailure(backupError("backup_invalid_source", "lock source data directory failed", nil))
	}
	defer releaseLock()
	stagingDir := backupDir + ".tmp"
	_ = os.RemoveAll(stagingDir)
	if err := os.MkdirAll(filepath.Dir(stagingDir), 0o755); err != nil {
		return finishFailure(backupError("backup_write_failed", "create backup parent directory failed", nil))
	}
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return finishFailure(backupError("backup_write_failed", "create backup staging directory failed", nil))
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	databaseInventory, repoRows, references, err := snapshotAndInventoryDatabase(ctx, dataDir, stagingDir)
	if err != nil {
		return finishFailure(err)
	}

	// Object storage through the ObjectStorage abstraction.
	objectInfos, err := objects.List(ctx)
	if err != nil {
		return finishFailure(backupError("backup_object_list_failed", "list object storage failed", nil))
	}
	sort.Slice(objectInfos, func(i, j int) bool { return objectInfos[i].SHA256 < objectInfos[j].SHA256 })
	objectManifest := make([]ObjectInventory, 0, len(objectInfos))
	objectSizes := map[string]int64{}
	for _, info := range objectInfos {
		if !backupDigestPattern.MatchString(info.SHA256) || info.SizeBytes < 0 {
			return finishFailure(backupError("backup_invalid_source", "object storage returned invalid inventory entry", map[string]any{"sha256": info.SHA256}))
		}
		if _, exists := objectSizes[info.SHA256]; exists {
			return finishFailure(backupError("backup_invalid_source", "object storage returned duplicate object", map[string]any{"sha256": info.SHA256}))
		}
		reader, err := objects.Open(ctx, info.SHA256)
		if err != nil {
			return finishFailure(backupError("backup_object_missing", "object content could not be opened", map[string]any{"sha256": info.SHA256}))
		}
		relativePath := "objects/" + info.SHA256[:2] + "/" + info.SHA256
		dest := filepath.Join(stagingDir, filepath.FromSlash(relativePath))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			reader.Close()
			return finishFailure(backupError("backup_write_failed", "create object backup directory failed", nil))
		}
		target, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			reader.Close()
			return finishFailure(backupError("backup_write_failed", "create object backup file failed", nil))
		}
		hasher := sha256.New()
		written, copyErr := copyWithContext(ctx, io.MultiWriter(target, hasher), reader)
		reader.Close()
		if copyErr == nil {
			copyErr = target.Sync()
		}
		closeErr := target.Close()
		if copyErr != nil || closeErr != nil {
			return finishFailure(backupError("backup_object_missing", "object content could not be read completely", map[string]any{"sha256": info.SHA256}))
		}
		actualSHA := hex.EncodeToString(hasher.Sum(nil))
		if written != info.SizeBytes || actualSHA != info.SHA256 {
			return finishFailure(backupError("backup_object_corrupt", "source object failed digest/size verification", map[string]any{"sha256": info.SHA256}))
		}
		objectSizes[info.SHA256] = written
		objectManifest = append(objectManifest, ObjectInventory{Path: relativePath, SHA256: info.SHA256, SizeBytes: written})
	}
	if err := validateObjectReferences(references, objectSizes); err != nil {
		return finishFailure(err)
	}

	// Bare Git repositories derived from the DB snapshot's repository rows.
	repoManifest := make([]RepositoryInventory, 0, len(repoRows))
	for _, row := range repoRows {
		sourceRepoDir := gitstore.BarePath(filepath.Join(dataDir, "git"), row.ID)
		relativePath := fmt.Sprintf("git/%d.git", row.ID)
		copied, err := copyRepositoryBare(ctx, sourceRepoDir, stagingDir, relativePath, row.ID)
		if err != nil {
			return finishFailure(err)
		}
		copied.ProjectID = row.ProjectID
		copied.Slug = row.Slug
		copied.DefaultBranch = row.DefaultBranch
		repoManifest = append(repoManifest, copied)
	}
	if err := verifyManifestRepositories(repoRows, repoManifest); err != nil {
		return finishFailure(err)
	}

	var serverConfigManifest *ServerConfigInventory
	sourceServerConfig := filepath.Join(dataDir, serverconfig.RepoDirName)
	if info, statErr := os.Stat(sourceServerConfig); statErr == nil {
		if !info.IsDir() {
			return finishFailure(backupError("backup_invalid_source", "server settings repository path is not a directory", map[string]any{"component": "server_config"}))
		}
		entries, readErr := os.ReadDir(sourceServerConfig)
		if readErr != nil {
			return finishFailure(backupError("backup_invalid_source", "server settings repository could not be inspected", map[string]any{"component": "server_config"}))
		}
		if len(entries) == 0 {
			// An empty directory left by an interrupted first creation counts as no repository.
		} else {
			refs, directories, files, err := copyBareRepository(ctx, sourceServerConfig, stagingDir, serverConfigBackupPath, map[string]any{"component": "server_config"})
			if err != nil {
				return finishFailure(err)
			}
			serverConfigManifest = &ServerConfigInventory{
				Path: serverConfigBackupPath, Refs: refs, Directories: directories, Files: files,
			}
		}
	} else if !os.IsNotExist(statErr) {
		return finishFailure(backupError("backup_invalid_source", "server settings repository could not be inspected", map[string]any{"component": "server_config"}))
	}

	keyManifest := make([]KeyInventory, 0)
	for _, name := range backupKeyNames {
		source := filepath.Join(dataDir, name)
		info, err := os.Stat(source)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return finishFailure(backupError("backup_key_missing", "key file could not be inspected", map[string]any{"name": name}))
		}
		if !info.Mode().IsRegular() {
			return finishFailure(backupError("backup_invalid_source", "key path is not a regular file", map[string]any{"name": name}))
		}
		sha, size, err := fileDigestAndSize(source)
		if err != nil {
			return finishFailure(backupError("backup_key_missing", "key file could not be read", map[string]any{"name": name}))
		}
		relativePath := "keys/" + name
		if err := copyFileWithDigest(ctx, source, filepath.Join(stagingDir, filepath.FromSlash(relativePath)), sha, size, 0o600); err != nil {
			return finishFailure(backupError("backup_write_failed", "key file could not be copied", map[string]any{"name": name}))
		}
		keyManifest = append(keyManifest, KeyInventory{Name: name, Path: relativePath, SHA256: sha, SizeBytes: size})
	}
	sort.Slice(keyManifest, func(i, j int) bool { return keyManifest[i].Name < keyManifest[j].Name })

	manifest := Manifest{
		Format: FormatName, FormatVersion: FormatVersion,
		Database: databaseInventory, Objects: objectManifest,
		Repositories: repoManifest, ServerConfig: serverConfigManifest, Keys: keyManifest,
	}
	if err := WriteManifest(filepath.Join(stagingDir, ManifestFile), manifest); err != nil {
		return finishFailure(backupError("backup_write_failed", "write backup manifest failed", nil))
	}
	// Verify the staged backup through the same integrity path before promotion.
	if _, err := verifyBackupDirectory(ctx, stagingDir); err != nil {
		return finishFailure(err)
	}
	manifest, _ = ReadManifest(stagingDir)
	if existing, err := os.Stat(backupDir); err == nil && existing.IsDir() {
		if err := os.Remove(backupDir); err != nil {
			return finishFailure(backupError("backup_write_failed", "remove empty backup destination failed", nil))
		}
	}
	if err := os.Rename(stagingDir, backupDir); err != nil {
		return finishFailure(backupError("backup_write_failed", "promote backup directory failed", nil))
	}
	cleanup = false
	_ = appendAuditLine(auditPath, backupAuditRecord{
		Action: "backup.created", InventoryHash: manifest.InventoryHash,
		DatabaseSHA: manifest.Database.SHA256, ObjectCount: len(manifest.Objects),
		RepositoryCount: len(manifest.Repositories), KeyCount: len(manifest.Keys),
		CreatedAt: now.UTC().Format(time.RFC3339Nano),
	})
	return CreateResult{BackupDir: backupDir, Manifest: manifest}, nil
}
