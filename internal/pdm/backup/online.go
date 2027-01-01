package backup

import (
	"context"
	"crypto/rand"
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
	"syscall"
	"time"

	sqlite "modernc.org/sqlite"

	"parametron/internal/pdm/backuppin"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/refbarrier"
	"parametron/internal/pdm/serverconfig"
)

var onlineBeforeCopyFile func(sourcePath, relative string)

const (
	// OnlineMarkerFile marks a backup folder created by the online/task path.
	// It is ignored by Verify and Restore.
	OnlineMarkerFile    = ".parametron-backup.marker"
	onlineMarkerContent = "parametron-pdm-online-backup-v1\n"
)

func isNotEnoughSpaceError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "no space left on device") ||
		strings.Contains(text, "database or disk is full") ||
		strings.Contains(text, "disk full") ||
		strings.Contains(text, "enospc")
}

// OnlineCreateOptions carries online backup inputs. BackupDir is the final
// timestamped folder name chosen by the caller/task layer.
type OnlineCreateOptions struct {
	DataDir   string
	BackupDir string
	Objects   objstore.Store
	Now       time.Time
	// AfterBarrier is a test seam invoked immediately after the barrier
	// releases (the database snapshot is already pinned).
	AfterBarrier func()
	// AvailableBytes is a test seam for free-space checks.
	AvailableBytes func(path string) (uint64, error)
}

type pinnedOnlineSnapshot struct {
	sqlDB    *sql.DB
	conn     *sql.Conn
	repoRows []sqliteRepositoryRow
	refsByID map[int64][]gitstore.GitRef
	barrier  time.Duration
}

func (p *pinnedOnlineSnapshot) close(ctx context.Context) {
	if p == nil {
		return
	}
	if p.conn != nil {
		_, _ = p.conn.ExecContext(ctx, "ROLLBACK")
		_ = p.conn.Close()
	}
	if p.sqlDB != nil {
		_ = p.sqlDB.Close()
	}
	p.conn = nil
	p.sqlDB = nil
}

func captureOnlinePoint(ctx context.Context, dataDir, gitRoot string) (*pinnedOnlineSnapshot, error) {
	sourceDB := filepath.Join(dataDir, "pdm.db")
	info, err := os.Stat(sourceDB)
	if err != nil || !info.Mode().IsRegular() {
		return nil, backupError("backup_database_missing", "source database is missing", nil)
	}
	start := time.Now()
	release := refbarrier.Lock(gitRoot)
	defer release()
	sqlDB, err := sql.Open("sqlite", sourceDB)
	if err != nil {
		return nil, backupError("backup_database_corrupt", "open source database failed", nil)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		_ = sqlDB.Close()
		return nil, backupError("backup_database_corrupt", "open source database connection failed", nil)
	}
	fail := func(err error) (*pinnedOnlineSnapshot, error) {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		_ = conn.Close()
		_ = sqlDB.Close()
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout = 5000`); err != nil {
		return fail(backupError("backup_database_corrupt", "prepare source database failed", nil))
	}
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return fail(backupError("backup_database_snapshot_failed", "begin source database snapshot failed", nil))
	}
	var ignored int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master`).Scan(&ignored); err != nil {
		return fail(backupError("backup_database_snapshot_failed", "pin source database snapshot failed", nil))
	}
	rows, err := conn.QueryContext(ctx, `SELECT id, project_id, slug, default_branch FROM repositories ORDER BY id ASC`)
	if err != nil {
		return fail(backupError("backup_integrity_failed", "repositories could not be read from snapshot", nil))
	}
	repoRows := make([]sqliteRepositoryRow, 0)
	for rows.Next() {
		var row sqliteRepositoryRow
		if err := rows.Scan(&row.ID, &row.ProjectID, &row.Slug, &row.DefaultBranch); err != nil {
			rows.Close()
			return fail(backupError("backup_integrity_failed", "repository scan from snapshot failed", nil))
		}
		repoRows = append(repoRows, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fail(backupError("backup_integrity_failed", "repositories could not be iterated from snapshot", nil))
	}
	rows.Close()
	refsByID := make(map[int64][]gitstore.GitRef, len(repoRows))
	for _, row := range repoRows {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		repoDir := gitstore.BarePath(gitRoot, row.ID)
		refs, refErr := gitstore.CaptureRefsDirect(ctx, repoDir)
		if refErr != nil {
			return fail(backupError("backup_git_corrupt", "capture repository refs failed", map[string]any{"repo_id": row.ID}))
		}
		refsByID[row.ID] = refs
	}
	return &pinnedOnlineSnapshot{
		sqlDB: sqlDB, conn: conn, repoRows: repoRows, refsByID: refsByID,
		barrier: time.Since(start),
	}, nil
}

func copyPinnedDatabase(ctx context.Context, conn *sql.Conn, destPath string) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
		return writeBackupFailure(err, nil)
	}
	_ = os.Remove(destPath)
	backupDone := false
	err := conn.Raw(func(driverConn any) error {
		backuper, ok := driverConn.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		})
		if !ok {
			return errors.New("sqlite driver does not expose online backup")
		}
		destination := destPath
		if strings.ContainsAny(destination, "?") {
			return errors.New("unsupported database snapshot destination path")
		}
		bck, err := backuper.NewBackup(destination)
		if err != nil {
			return err
		}
		for more := true; more; {
			if err := ctx.Err(); err != nil {
				_ = bck.Finish()
				return err
			}
			more, err = bck.Step(1024)
			if err != nil {
				_ = bck.Finish()
				return err
			}
		}
		if err := bck.Finish(); err != nil {
			return err
		}
		backupDone = true
		return nil
	})
	if err != nil {
		if isNotEnoughSpaceError(err) {
			return backupError("not_enough_space", "not enough free space to write backup", nil)
		}
		return backupError("backup_database_snapshot_failed", "consistent sqlite snapshot failed", nil)
	}
	if !backupDone {
		return backupError("backup_database_snapshot_failed", "consistent sqlite snapshot failed", nil)
	}
	return nil
}

type onlineObjectNeeds struct {
	required map[string]int64
	optional map[string]int64
}

func onlineObjectNeedsFromSnapshot(ctx context.Context, snap *pinnedOnlineSnapshot, gitRoot string) (onlineObjectNeeds, error) {
	needs := onlineObjectNeeds{required: map[string]int64{}, optional: map[string]int64{}}
	// Durable database object references are required.
	referenceQueries := []string{
		`SELECT sha256, size_bytes FROM lfs_objects ORDER BY id ASC`,
		`SELECT sha256, size_bytes FROM artifacts ORDER BY id ASC`,
		`SELECT manifest_sha256, length(CAST(manifest_json AS BLOB)) FROM record_packages ORDER BY id ASC`,
		`SELECT payload_sha256, length(CAST(payload_json AS BLOB)) FROM normalized_records ORDER BY id ASC`,
		`SELECT sha256, size_bytes FROM record_package_raw_evidence ORDER BY id ASC`,
		`SELECT sha256, size_bytes FROM record_package_artifact_files ORDER BY id ASC`,
		`SELECT sha256, size_bytes FROM work_item_attachments ORDER BY id ASC`,
	}
	for _, query := range referenceQueries {
		rows, err := snap.conn.QueryContext(ctx, query)
		if err != nil {
			return needs, backupError("backup_integrity_failed", "object reference query failed", nil)
		}
		for rows.Next() {
			var sha string
			var size int64
			if err := rows.Scan(&sha, &size); err != nil {
				rows.Close()
				return needs, backupError("backup_integrity_failed", "object reference scan failed", nil)
			}
			if !backupDigestPattern.MatchString(sha) || size < 0 {
				rows.Close()
				return needs, backupError("backup_integrity_failed", "object reference is invalid", map[string]any{"sha256": sha})
			}
			if existing, ok := needs.required[sha]; ok && existing != size {
				rows.Close()
				return needs, backupError("backup_integrity_failed", "object reference size conflicts", map[string]any{"sha256": sha})
			}
			needs.required[sha] = size
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return needs, backupError("backup_integrity_failed", "object reference iteration failed", nil)
		}
		rows.Close()
	}

	// Captured commit trees need their content-addressed file objects.
	for _, row := range snap.repoRows {
		repoDir := gitstore.BarePath(gitRoot, row.ID)
		capturedObjects := make([]string, 0, len(snap.refsByID[row.ID]))
		for _, ref := range snap.refsByID[row.ID] {
			capturedObjects = append(capturedObjects, ref.Object)
		}
		files, err := gitstore.ListTreeFilesAtObjects(ctx, repoDir, capturedObjects)
		if err != nil {
			return needs, backupError("backup_git_corrupt", "read captured ref trees failed", map[string]any{"repo_id": row.ID})
		}
		for _, file := range files {
			if !backupDigestPattern.MatchString(file.SHA256) || file.SizeBytes < 0 {
				return needs, backupError("backup_integrity_failed", "captured commit file identity is invalid", map[string]any{"repo_id": row.ID, "path": file.Path})
			}
			if existing, ok := needs.required[file.SHA256]; ok && existing != file.SizeBytes {
				return needs, backupError("backup_integrity_failed", "captured commit file size conflicts with database", map[string]any{"sha256": file.SHA256})
			}
			needs.required[file.SHA256] = file.SizeBytes
		}
	}

	// Prepared check-in and merge intents are optional: an unfinished upload may
	// name an object that is not present yet and must not fail the backup.
	intentRows, err := snap.conn.QueryContext(ctx, `SELECT changes_json FROM checkin_intents WHERE status = 'prepared'`)
	if err != nil {
		return needs, backupError("backup_integrity_failed", "prepared check-in intents could not be read", nil)
	}
	for intentRows.Next() {
		var raw string
		if err := intentRows.Scan(&raw); err != nil {
			intentRows.Close()
			return needs, backupError("backup_integrity_failed", "prepared check-in intent scan failed", nil)
		}
		var changes []model.CheckinChange
		if err := json.Unmarshal([]byte(raw), &changes); err != nil {
			intentRows.Close()
			return needs, backupError("backup_integrity_failed", "prepared check-in intent is invalid", nil)
		}
		for _, change := range changes {
			if strings.EqualFold(change.Action, "delete") || !backupDigestPattern.MatchString(change.SHA256) {
				continue
			}
			if _, required := needs.required[change.SHA256]; !required {
				needs.optional[change.SHA256] = 0
			}
		}
	}
	if err := intentRows.Err(); err != nil {
		intentRows.Close()
		return needs, backupError("backup_integrity_failed", "prepared check-in intents could not be iterated", nil)
	}
	intentRows.Close()

	mergeRows, err := snap.conn.QueryContext(ctx, `SELECT objects_json FROM merge_intents WHERE status IN ('prepared', 'completed')`)
	if err != nil {
		return needs, backupError("backup_integrity_failed", "merge intent objects could not be read", nil)
	}
	for mergeRows.Next() {
		var raw string
		if err := mergeRows.Scan(&raw); err != nil {
			mergeRows.Close()
			return needs, backupError("backup_integrity_failed", "merge intent objects scan failed", nil)
		}
		var entries []map[string]any
		if err := json.Unmarshal([]byte(raw), &entries); err != nil {
			mergeRows.Close()
			return needs, backupError("backup_integrity_failed", "merge intent objects are invalid", nil)
		}
		for _, entry := range entries {
			sha, _ := entry["SHA256"].(string)
			if sha == "" {
				sha, _ = entry["sha256"].(string)
			}
			if !backupDigestPattern.MatchString(sha) {
				continue
			}
			if _, required := needs.required[sha]; required {
				continue
			}
			if _, already := needs.optional[sha]; already {
				continue
			}
			var size int64
			for _, key := range []string{"SizeBytes", "size_bytes", "sizeBytes"} {
				if value, ok := entry[key].(float64); ok && value >= 0 {
					size = int64(value)
					break
				}
			}
			needs.optional[sha] = size
		}
	}
	if err := mergeRows.Err(); err != nil {
		mergeRows.Close()
		return needs, backupError("backup_integrity_failed", "merge intent objects could not be iterated", nil)
	}
	mergeRows.Close()
	return needs, nil
}

func copyOnlineObjects(ctx context.Context, stagingDir string, objects objstore.Store, needs onlineObjectNeeds) ([]ObjectInventory, error) {
	all := make([]string, 0, len(needs.required)+len(needs.optional))
	for sha := range needs.required {
		all = append(all, sha)
	}
	for sha := range needs.optional {
		if _, ok := needs.required[sha]; !ok {
			all = append(all, sha)
		}
	}
	sort.Strings(all)
	manifest := make([]ObjectInventory, 0, len(all))
	sizes := make(map[string]int64, len(all))
	for _, sha := range all {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		requiredSize, required := needs.required[sha]
		reader, err := objects.Open(ctx, sha)
		if err != nil {
			if !required {
				continue
			}
			return nil, backupError("backup_object_missing", "object content could not be opened", map[string]any{"sha256": sha})
		}
		relativePath := "objects/" + sha[:2] + "/" + sha
		dest := filepath.Join(stagingDir, filepath.FromSlash(relativePath))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			reader.Close()
			return nil, writeBackupFailure(err, map[string]any{"sha256": sha})
		}
		target, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			reader.Close()
			return nil, writeBackupFailure(err, map[string]any{"sha256": sha})
		}
		hasher := sha256.New()
		written, copyErr := copyWithContext(ctx, io.MultiWriter(target, hasher), reader)
		reader.Close()
		if copyErr == nil {
			copyErr = target.Sync()
		}
		closeErr := target.Close()
		if copyErr != nil || closeErr != nil {
			_ = os.Remove(dest)
			if isNotEnoughSpaceError(copyErr) || isNotEnoughSpaceError(closeErr) {
				return nil, backupError("not_enough_space", "not enough free space to write backup", nil)
			}
			if copyErr != nil {
				return nil, backupError("backup_object_missing", "object content could not be read completely", map[string]any{"sha256": sha})
			}
			return nil, backupError("backup_write_failed", "object backup file close failed", map[string]any{"sha256": sha})
		}
		actualSHA := hex.EncodeToString(hasher.Sum(nil))
		sizeMismatch := actualSHA != sha || (requiredSize > 0 && written != requiredSize)
		if sizeMismatch {
			_ = os.Remove(dest)
			return nil, backupError("backup_object_corrupt", "source object failed digest/size verification", map[string]any{"sha256": sha})
		}
		sizes[sha] = written
		manifest = append(manifest, ObjectInventory{Path: relativePath, SHA256: sha, SizeBytes: written})
	}
	return manifest, nil
}

func onlineMarkerBytes() []byte { return []byte(onlineMarkerContent) }

func syncDirPath(path string) {
	file, err := os.Open(path)
	if err == nil {
		_ = file.Sync()
		_ = file.Close()
	}
}

func createOnlineStaging(backupDir string, now time.Time) (string, error) {
	parent := filepath.Dir(backupDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", writeBackupFailure(err, nil)
	}
	nonceBytes := make([]byte, 6)
	if _, err := rand.Read(nonceBytes); err != nil {
		return "", backupError("backup_write_failed", "generate staging nonce failed", nil)
	}
	name := fmt.Sprintf(".parametron-backup-staging-%s-%s", now.UTC().Format("20060102T150405Z"), hex.EncodeToString(nonceBytes))
	staging := filepath.Join(parent, name)
	if err := os.Mkdir(staging, 0o700); err != nil {
		return "", writeBackupFailure(err, nil)
	}
	markerPath := filepath.Join(staging, OnlineMarkerFile)
	if err := os.WriteFile(markerPath, onlineMarkerBytes(), 0o600); err != nil {
		_ = os.RemoveAll(staging)
		return "", writeBackupFailure(err, nil)
	}
	syncDirPath(staging)
	return staging, nil
}

func shouldSkipRepoCopyName(name string) bool {
	return strings.HasPrefix(name, "tmp_") || strings.HasSuffix(name, ".lock")
}

func writeBackupFailure(err error, details map[string]any) error {
	if isNotEnoughSpaceError(err) {
		return backupError("not_enough_space", "not enough free space to write backup", nil)
	}
	var domainErr *model.Error
	if errors.As(err, &domainErr) {
		return err
	}
	if details == nil {
		details = map[string]any{}
	}
	return backupError("backup_write_failed", "write backup file failed", details)
}

func copyOnlineRepository(ctx context.Context, sourceDir, stagingDir, relativeRepoPath string, repoID int64, refs []gitstore.GitRef) (RepositoryInventory, error) {
	details := map[string]any{"repo_id": repoID}
	info, err := os.Stat(sourceDir)
	if err != nil || !info.IsDir() {
		return RepositoryInventory{}, backupError("backup_git_missing", "source bare git repository is missing", details)
	}
	destRoot := filepath.Join(stagingDir, filepath.FromSlash(relativeRepoPath))
	if err := os.MkdirAll(destRoot, 0o755); err != nil {
		return RepositoryInventory{}, writeBackupFailure(err, details)
	}
	dirs := map[string]struct{}{}
	files := map[string]FileInventory{}
	ensureDir := func(rel string) error {
		if rel == "" || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if !validBackupRelativePath(rel, false) {
			return backupError("backup_invalid_source", "git repository contains unsafe path", map[string]any{"repo_id": repoID, "path": rel})
		}
		if _, ok := dirs[rel]; ok {
			return nil
		}
		if err := os.MkdirAll(filepath.Join(destRoot, filepath.FromSlash(rel)), 0o755); err != nil {
			return writeBackupFailure(err, map[string]any{"repo_id": repoID, "path": rel})
		}
		dirs[rel] = struct{}{}
		return nil
	}
	// copyFile returns skipped=true when the source file disappeared while the
	// repository was being copied; a vanished temporary file is not a failure.
	copyFile := func(sourcePath, relative string) (bool, error) {
		relative = filepath.ToSlash(relative)
		if !validBackupRelativePath(relative, false) {
			return false, backupError("backup_invalid_source", "git repository contains unsafe path", map[string]any{"repo_id": repoID, "path": relative})
		}
		if onlineBeforeCopyFile != nil {
			onlineBeforeCopyFile(sourcePath, relative)
		}
		fileInfo, err := os.Stat(sourcePath)
		if err != nil {
			if os.IsNotExist(err) {
				return true, nil
			}
			return false, err
		}
		if !fileInfo.Mode().IsRegular() {
			return false, backupError("backup_invalid_source", "git repository contains unsupported file type", map[string]any{"repo_id": repoID, "path": relative})
		}
		if err := ensureDir(filepath.Dir(relative)); err != nil {
			return false, err
		}
		dest := filepath.Join(destRoot, filepath.FromSlash(relative))
		source, err := os.Open(sourcePath)
		if err != nil {
			if os.IsNotExist(err) {
				return true, nil
			}
			return false, err
		}
		target, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			_ = source.Close()
			return false, writeBackupFailure(err, map[string]any{"repo_id": repoID, "path": relative})
		}
		hasher := sha256.New()
		written, copyErr := copyWithContext(ctx, io.MultiWriter(target, hasher), source)
		_ = source.Close()
		if copyErr == nil {
			copyErr = target.Sync()
		}
		closeErr := target.Close()
		if copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			_ = os.Remove(dest)
			if os.IsNotExist(copyErr) {
				return true, nil
			}
			return false, writeBackupFailure(copyErr, map[string]any{"repo_id": repoID, "path": relative})
		}
		files[relative] = FileInventory{Path: relative, SHA256: hex.EncodeToString(hasher.Sum(nil)), SizeBytes: written}
		return false, nil
	}

	// Copy only the top-level files Git needs; hooks, logs, temporary and lock
	// files are never copied. Refs and objects are handled separately.
	for _, name := range []string{"HEAD", "config", "description"} {
		if err := ctx.Err(); err != nil {
			return RepositoryInventory{}, err
		}
		sourcePath := filepath.Join(sourceDir, name)
		entryInfo, lstatErr := os.Lstat(sourcePath)
		if lstatErr != nil {
			if os.IsNotExist(lstatErr) {
				continue
			}
			return RepositoryInventory{}, wrapBackupError(lstatErr)
		}
		if entryInfo.Mode()&os.ModeSymlink != 0 || !entryInfo.Mode().IsRegular() {
			return RepositoryInventory{}, backupError("backup_invalid_source", "git repository contains unsupported file type", map[string]any{"repo_id": repoID, "path": name})
		}
		_, copyErr := copyFile(sourcePath, name)
		if copyErr != nil {
			return RepositoryInventory{}, wrapBackupError(copyErr)
		}
	}

	// info directory (exclude, attributes, etc.) is the only top-level
	// subdirectory copied besides objects and the written refs.
	infoSource := filepath.Join(sourceDir, "info")
	if infoStat, lstatErr := os.Lstat(infoSource); lstatErr == nil {
		if infoStat.Mode()&os.ModeSymlink != 0 || !infoStat.IsDir() {
			return RepositoryInventory{}, backupError("backup_invalid_source", "git repository info path is unsafe", details)
		}
		walkErr := filepath.WalkDir(infoSource, func(path string, child os.DirEntry, childErr error) error {
			if childErr != nil {
				if os.IsNotExist(childErr) {
					return nil
				}
				return childErr
			}
			if child.Type()&os.ModeSymlink != 0 {
				return backupError("backup_invalid_source", "git repository contains symlink", details)
			}
			relative, err := filepath.Rel(sourceDir, path)
			if err != nil {
				return err
			}
			if shouldSkipRepoCopyName(child.Name()) {
				if child.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if child.IsDir() {
				return ensureDir(relative)
			}
			if !child.Type().IsRegular() {
				return backupError("backup_invalid_source", "git repository contains unsupported file type", details)
			}
			_, err = copyFile(path, relative)
			return err
		})
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				// info directory vanished while walking; nothing to copy.
			} else {
				return RepositoryInventory{}, wrapBackupError(walkErr)
			}
		}
	} else if !os.IsNotExist(lstatErr) {
		return RepositoryInventory{}, wrapBackupError(lstatErr)
	}

	// Objects: copy all finished loose objects and complete pack files, skipping
	// tmp_* and *.lock files. A file that disappears during the copy is skipped.
	objectsSource := filepath.Join(sourceDir, "objects")
	if objectInfo, statErr := os.Lstat(objectsSource); statErr == nil {
		if objectInfo.Mode()&os.ModeSymlink != 0 || !objectInfo.IsDir() {
			return RepositoryInventory{}, backupError("backup_invalid_source", "git objects path is unsafe", details)
		}
		if err := ensureDir("objects"); err != nil {
			return RepositoryInventory{}, err
		}
		objEntries, err := os.ReadDir(objectsSource)
		if err != nil {
			if !os.IsNotExist(err) {
				return RepositoryInventory{}, wrapBackupError(err)
			}
			objEntries = nil
		}
		for _, objEntry := range objEntries {
			if err := ctx.Err(); err != nil {
				return RepositoryInventory{}, err
			}
			objName := objEntry.Name()
			if shouldSkipRepoCopyName(objName) {
				continue
			}
			objPath := filepath.Join(objectsSource, objName)
			if objEntry.Type()&os.ModeSymlink != 0 {
				return RepositoryInventory{}, backupError("backup_invalid_source", "git objects path contains symlink", details)
			}
			if objEntry.IsDir() {
				if objName == "pack" {
					if err := ensureDir("objects/pack"); err != nil {
						return RepositoryInventory{}, err
					}
					packEntries, err := os.ReadDir(objPath)
					if err != nil {
						if os.IsNotExist(err) {
							continue
						}
						return RepositoryInventory{}, wrapBackupError(err)
					}
					names := map[string]os.DirEntry{}
					packNames := make([]string, 0)
					for _, pe := range packEntries {
						if shouldSkipRepoCopyName(pe.Name()) {
							continue
						}
						if pe.Type()&os.ModeSymlink != 0 {
							return RepositoryInventory{}, backupError("backup_invalid_source", "git pack path contains symlink", details)
						}
						if !pe.Type().IsRegular() {
							continue
						}
						names[pe.Name()] = pe
						if strings.HasSuffix(pe.Name(), ".pack") {
							packNames = append(packNames, pe.Name())
						}
					}
					sort.Strings(packNames)
					for _, packName := range packNames {
						prefix := strings.TrimSuffix(packName, ".pack")
						idxName := prefix + ".idx"
						if _, hasIdx := names[idxName]; !hasIdx {
							continue // unfinished pack pair
						}
						packRel := "objects/pack/" + packName
						skipped, err := copyFile(filepath.Join(objPath, packName), packRel)
						if err != nil {
							return RepositoryInventory{}, wrapBackupError(err)
						}
						if skipped {
							continue
						}
						idxRel := "objects/pack/" + idxName
						skipped, err = copyFile(filepath.Join(objPath, idxName), idxRel)
						if err != nil {
							return RepositoryInventory{}, wrapBackupError(err)
						}
						if skipped {
							delete(files, packRel)
							_ = os.Remove(filepath.Join(destRoot, filepath.FromSlash(packRel)))
							continue
						}
						for _, extra := range []string{prefix + ".rev", prefix + ".bitmap"} {
							if _, ok := names[extra]; !ok {
								continue
							}
							if _, err := copyFile(filepath.Join(objPath, extra), "objects/pack/"+extra); err != nil {
								return RepositoryInventory{}, wrapBackupError(err)
							}
						}
					}
					for _, pe := range packEntries {
						name := pe.Name()
						if shouldSkipRepoCopyName(name) {
							continue
						}
						if strings.HasSuffix(name, ".pack") || strings.HasSuffix(name, ".idx") ||
							strings.HasSuffix(name, ".rev") || strings.HasSuffix(name, ".bitmap") {
							continue
						}
						if pe.Type()&os.ModeSymlink != 0 {
							return RepositoryInventory{}, backupError("backup_invalid_source", "git pack path contains symlink", details)
						}
						if !pe.Type().IsRegular() {
							continue
						}
						if _, err := copyFile(filepath.Join(objPath, name), "objects/pack/"+name); err != nil {
							return RepositoryInventory{}, wrapBackupError(err)
						}
					}
					continue
				}
				if err := ensureDir("objects/" + objName); err != nil {
					return RepositoryInventory{}, err
				}
				entries, err := os.ReadDir(objPath)
				if err != nil {
					if os.IsNotExist(err) {
						continue
					}
					return RepositoryInventory{}, wrapBackupError(err)
				}
				for _, fileEntry := range entries {
					if shouldSkipRepoCopyName(fileEntry.Name()) {
						continue
					}
					if fileEntry.Type()&os.ModeSymlink != 0 {
						return RepositoryInventory{}, backupError("backup_invalid_source", "git objects path contains symlink", details)
					}
					if fileEntry.IsDir() {
						// Nested object dirs (e.g. info) are copied recursively below.
						continue
					}
					if !fileEntry.Type().IsRegular() {
						continue
					}
					if _, err := copyFile(filepath.Join(objPath, fileEntry.Name()), "objects/"+objName+"/"+fileEntry.Name()); err != nil {
						return RepositoryInventory{}, wrapBackupError(err)
					}
				}
				for _, nested := range entries {
					if !nested.IsDir() || shouldSkipRepoCopyName(nested.Name()) {
						continue
					}
					nestedPath := filepath.Join(objPath, nested.Name())
					walkErr := filepath.WalkDir(nestedPath, func(path string, child os.DirEntry, walkErr error) error {
						if walkErr != nil {
							if os.IsNotExist(walkErr) {
								return nil
							}
							return walkErr
						}
						if child.Type()&os.ModeSymlink != 0 {
							return backupError("backup_invalid_source", "git objects path contains symlink", details)
						}
						relative, err := filepath.Rel(sourceDir, path)
						if err != nil {
							return err
						}
						if shouldSkipRepoCopyName(child.Name()) {
							if child.IsDir() {
								return filepath.SkipDir
							}
							return nil
						}
						if child.IsDir() {
							return ensureDir(relative)
						}
						if !child.Type().IsRegular() {
							return nil
						}
						_, err = copyFile(path, relative)
						return err
					})
					if walkErr != nil && !os.IsNotExist(walkErr) {
						return RepositoryInventory{}, wrapBackupError(walkErr)
					}
				}
				continue
			}
			if !objEntry.Type().IsRegular() {
				continue
			}
			if _, err := copyFile(objPath, "objects/"+objName); err != nil {
				return RepositoryInventory{}, wrapBackupError(err)
			}
		}
	}

	// Write captured refs exactly as loose refs.
	if err := ensureDir("refs"); err != nil {
		return RepositoryInventory{}, err
	}
	if err := ensureDir("refs/heads"); err != nil {
		return RepositoryInventory{}, err
	}
	if err := ensureDir("refs/tags"); err != nil {
		return RepositoryInventory{}, err
	}
	sortedRefs := append(make([]gitstore.GitRef, 0, len(refs)), refs...)
	sort.Slice(sortedRefs, func(i, j int) bool { return sortedRefs[i].Name < sortedRefs[j].Name })
	for _, ref := range sortedRefs {
		if !strings.HasPrefix(ref.Name, "refs/") || strings.Contains(ref.Name, "..") || strings.HasSuffix(ref.Name, ".lock") || !validBackupRelativePath(ref.Name, false) {
			return RepositoryInventory{}, backupError("backup_invalid_source", "captured git ref name is unsafe", map[string]any{"repo_id": repoID})
		}
		if err := ensureDir(filepath.Dir(ref.Name)); err != nil {
			return RepositoryInventory{}, err
		}
		dest := filepath.Join(destRoot, filepath.FromSlash(ref.Name))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return RepositoryInventory{}, wrapBackupError(err)
		}
		content := []byte(ref.Object + "\n")
		if err := os.WriteFile(dest, content, 0o644); err != nil {
			return RepositoryInventory{}, wrapBackupError(err)
		}
		sum := sha256.Sum256(content)
		files[ref.Name] = FileInventory{Path: ref.Name, SHA256: hex.EncodeToString(sum[:]), SizeBytes: int64(len(content))}
	}

	actualDirs := make([]string, 0, len(dirs))
	if err := filepath.WalkDir(destRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == destRoot {
			return nil
		}
		if entry.IsDir() {
			relative, err := filepath.Rel(destRoot, path)
			if err != nil {
				return err
			}
			actualDirs = append(actualDirs, filepath.ToSlash(relative))
		}
		return nil
	}); err != nil {
		return RepositoryInventory{}, wrapBackupError(err)
	}
	sort.Strings(actualDirs)
	directoryList := actualDirs
	fileList := make([]FileInventory, 0, len(files))
	for _, file := range files {
		fileList = append(fileList, file)
	}
	sort.Slice(fileList, func(i, j int) bool { return fileList[i].Path < fileList[j].Path })
	return RepositoryInventory{
		ID: repoID, Path: relativeRepoPath, Refs: sortedRefs, Directories: directoryList, Files: fileList,
	}, nil
}

func copyOnlineServerConfig(ctx context.Context, dataDir, stagingDir string) (*ServerConfigInventory, error) {
	source := serverconfig.RepoPath(dataDir)
	release, err := serverconfig.AcquireLock(ctx, dataDir)
	if err != nil {
		if isNotEnoughSpaceError(err) {
			return nil, backupError("not_enough_space", "not enough free space to write backup", nil)
		}
		return nil, backupError("backup_invalid_source", "lock source settings for copy failed", nil)
	}
	defer release()
	info, statErr := os.Stat(source)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return nil, nil
		}
		return nil, backupError("backup_invalid_source", "server settings repository could not be inspected", map[string]any{"component": "server_config"})
	}
	if !info.IsDir() {
		return nil, backupError("backup_invalid_source", "server settings repository path is not a directory", map[string]any{"component": "server_config"})
	}
	entries, readErr := os.ReadDir(source)
	if readErr != nil {
		return nil, backupError("backup_invalid_source", "server settings repository could not be inspected", map[string]any{"component": "server_config"})
	}
	if len(entries) == 0 {
		return nil, nil
	}
	refs, directories, files, err := copyBareRepository(ctx, source, stagingDir, serverConfigBackupPath, map[string]any{"component": "server_config"})
	if err != nil {
		return nil, err
	}
	return &ServerConfigInventory{Path: serverConfigBackupPath, Refs: refs, Directories: directories, Files: files}, nil
}

func nearestExistingDirectory(path string) (string, error) {
	current := filepath.Clean(path)
	for {
		info, err := os.Stat(current)
		if err == nil {
			if !info.IsDir() {
				return "", fmt.Errorf("path is not a directory: %s", current)
			}
			return current, nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		current = parent
	}
}

func onlineDiskAvailable(path string) (uint64, error) {
	var stats syscall.Statfs_t
	if err := syscall.Statfs(path, &stats); err != nil {
		return 0, err
	}
	return stats.Bavail * uint64(stats.Bsize), nil
}

func walkFileSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.Type().IsRegular() {
			if info, infoErr := entry.Info(); infoErr == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

// CreateOnline creates a consistent backup while normal writes continue. It
// writes no audit sidecar; scheduled callers record DB audit events. The backup
// root directory is mode 0700 and contains the ownership marker used by task
// cleanup/retention later.
func CreateOnline(ctx context.Context, opts OnlineCreateOptions) (CreateResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var stagingDir string
	cleanup := true
	finishFailure := func(err error) (CreateResult, error) {
		if err != nil && isNotEnoughSpaceError(err) {
			err = backupError("not_enough_space", "not enough free space to write backup", nil)
		}
		err = wrapBackupError(err)
		if cleanup && stagingDir != "" {
			_ = os.RemoveAll(stagingDir)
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
	info, err := os.Stat(dataDir)
	if err != nil || !info.IsDir() {
		return finishFailure(backupError("backup_invalid_source", "source data directory is missing", nil))
	}
	if backupDir == dataDir || strings.HasPrefix(backupDir, dataDir+string(filepath.Separator)) ||
		strings.HasPrefix(dataDir, backupDir+string(filepath.Separator)) {
		return finishFailure(backupError("backup_invalid_destination", "backup directory must be outside the data directory", nil))
	}
	if existing, statErr := os.Stat(backupDir); statErr == nil {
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
	} else if !os.IsNotExist(statErr) {
		return finishFailure(backupError("backup_invalid_destination", "inspect backup destination failed", nil))
	}
	objects := opts.Objects
	if objects == nil {
		objects = objstore.NewLocal(filepath.Join(dataDir, "objects"))
	}
	releasePin := backuppin.Acquire(dataDir)
	defer releasePin()

	gitRoot := filepath.Join(dataDir, "git")
	snap, err := captureOnlinePoint(ctx, dataDir, gitRoot)
	if err != nil {
		return finishFailure(err)
	}
	defer func() { snap.close(context.WithoutCancel(ctx)) }()
	if opts.AfterBarrier != nil {
		opts.AfterBarrier()
	}
	needs, err := onlineObjectNeedsFromSnapshot(ctx, snap, gitRoot)
	if err != nil {
		return finishFailure(err)
	}

	// Free-space check before creating staging; includes S3 object sizes from
	// snapshot metadata.
	estimate := int64(0)
	if dbInfo, statErr := os.Stat(filepath.Join(dataDir, "pdm.db")); statErr == nil {
		estimate += dbInfo.Size()
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if walInfo, statErr := os.Stat(filepath.Join(dataDir, "pdm.db") + suffix); statErr == nil {
			estimate += walInfo.Size()
		}
	}
	estimate += walkFileSize(gitRoot)
	for _, size := range needs.required {
		estimate += size
	}
	for _, size := range needs.optional {
		estimate += size
	}
	estimate += walkFileSize(serverconfig.RepoPath(dataDir))
	for _, name := range backupKeyNames {
		if keyInfo, statErr := os.Stat(filepath.Join(dataDir, name)); statErr == nil {
			estimate += keyInfo.Size()
		}
	}
	margin := int64(1 << 20)
	if tenth := estimate / 10; tenth > margin {
		margin = tenth
	}
	requiredBytes := estimate + margin
	availableFunc := opts.AvailableBytes
	if availableFunc == nil {
		availableFunc = onlineDiskAvailable
	}
	checkPath, ancestorErr := nearestExistingDirectory(backupDir)
	if ancestorErr != nil {
		return finishFailure(backupError("backup_invalid_destination", "backup destination free space could not be checked", nil))
	}
	available, availErr := availableFunc(checkPath)
	if availErr != nil {
		return finishFailure(backupError("backup_invalid_destination", "backup destination free space could not be checked", nil))
	}
	if available < uint64(requiredBytes) {
		return finishFailure(backupError("not_enough_space", "not enough free space for backup", map[string]any{
			"required_bytes": requiredBytes, "available_bytes": available,
		}))
	}

	stagingDir, err = createOnlineStaging(backupDir, now)
	if err != nil {
		return finishFailure(err)
	}
	snapshotPath := filepath.Join(stagingDir, filepath.FromSlash(defaultDatabasePath))
	if err := copyPinnedDatabase(ctx, snap.conn, snapshotPath); err != nil {
		return finishFailure(err)
	}
	// Release the source snapshot connection before continuing; the snapshot
	// file is now self-contained.
	snap.close(ctx)
	databaseInventory, repoRows, _, err := inventoryDatabase(ctx, snapshotPath, defaultDatabasePath, false)
	if err != nil {
		return finishFailure(err)
	}
	if len(repoRows) != len(snap.repoRows) {
		return finishFailure(backupError("backup_integrity_failed", "snapshot repositories do not match captured repositories", nil))
	}
	for _, row := range repoRows {
		if _, ok := snap.refsByID[row.ID]; !ok {
			return finishFailure(backupError("backup_integrity_failed", "captured refs missing for snapshot repository", map[string]any{"repo_id": row.ID}))
		}
	}
	repoManifest := make([]RepositoryInventory, 0, len(repoRows))
	for _, row := range repoRows {
		sourceRepoDir := gitstore.BarePath(gitRoot, row.ID)
		relativePath := fmt.Sprintf("git/%d.git", row.ID)
		copied, err := copyOnlineRepository(ctx, sourceRepoDir, stagingDir, relativePath, row.ID, snap.refsByID[row.ID])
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
	objectManifest, err := copyOnlineObjects(ctx, stagingDir, objects, needs)
	if err != nil {
		return finishFailure(err)
	}
	if err := validateObjectReferences(convertReferences(needs.required), mapSizes(objectManifest)); err != nil {
		return finishFailure(err)
	}
	serverConfigManifest, err := copyOnlineServerConfig(ctx, dataDir, stagingDir)
	if err != nil {
		return finishFailure(err)
	}
	keyManifest := make([]KeyInventory, 0)
	for _, name := range backupKeyNames {
		source := filepath.Join(dataDir, name)
		info, statErr := os.Stat(source)
		if statErr != nil {
			if os.IsNotExist(statErr) {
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
		if err := os.MkdirAll(filepath.Join(stagingDir, "keys"), 0o700); err != nil {
			return finishFailure(writeBackupFailure(err, map[string]any{"name": name}))
		}
		if err := copyFileWithDigest(ctx, source, filepath.Join(stagingDir, filepath.FromSlash(relativePath)), sha, size, 0o600); err != nil {
			return finishFailure(writeBackupFailure(err, map[string]any{"name": name}))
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
		return finishFailure(writeBackupFailure(err, nil))
	}
	if _, err := verifyBackupDirectory(ctx, stagingDir); err != nil {
		return finishFailure(err)
	}
	manifest, _ = ReadManifest(stagingDir)
	_ = os.Chmod(stagingDir, 0o700)
	syncDirPath(stagingDir)
	if existing, statErr := os.Stat(backupDir); statErr == nil && existing.IsDir() {
		if err := os.Remove(backupDir); err != nil {
			return finishFailure(writeBackupFailure(err, nil))
		}
	}
	if err := os.Rename(stagingDir, backupDir); err != nil {
		return finishFailure(writeBackupFailure(err, nil))
	}
	cleanup = false
	return CreateResult{BackupDir: backupDir, Manifest: manifest, BarrierDuration: snap.barrier}, nil
}

func convertReferences(required map[string]int64) []sqliteObjectReference {
	refs := make([]sqliteObjectReference, 0, len(required))
	for sha, size := range required {
		refs = append(refs, sqliteObjectReference{Source: "snapshot", SHA256: sha, SizeBytes: size})
	}
	return refs
}

func mapSizes(objects []ObjectInventory) map[string]int64 {
	out := make(map[string]int64, len(objects))
	for _, object := range objects {
		out[object.SHA256] = object.SizeBytes
	}
	return out
}
