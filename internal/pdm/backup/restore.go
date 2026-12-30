package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"parametron/internal/pdm/objstore"
)

func targetAuditSafe(targetAbs string) bool {
	if targetAbs == "" {
		return false
	}
	clean := filepath.Clean(targetAbs)
	return clean != "/" && clean != string(filepath.Separator) && clean != "."
}

func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+string(filepath.Separator)) || strings.HasPrefix(b, a+string(filepath.Separator))
}

func verifyObjectStoreObjects(ctx context.Context, store objstore.Store, objects []ObjectInventory) error {
	for _, object := range objects {
		info, err := store.Stat(ctx, object.SHA256)
		if err != nil || info.SizeBytes != object.SizeBytes {
			return backupError("restore_verification_failed", "restored object metadata failed verification", map[string]any{
				"component": "object", "sha256": object.SHA256,
			})
		}
		reader, err := store.Open(ctx, object.SHA256)
		if err != nil {
			return backupError("restore_verification_failed", "restored object could not be opened", map[string]any{
				"component": "object", "sha256": object.SHA256,
			})
		}
		hasher := sha256.New()
		written, copyErr := io.Copy(hasher, reader)
		reader.Close()
		if copyErr != nil || written != object.SizeBytes || hex.EncodeToString(hasher.Sum(nil)) != object.SHA256 {
			return backupError("restore_verification_failed", "restored object failed digest/size verification", map[string]any{
				"component": "object", "sha256": object.SHA256,
			})
		}
	}
	return nil
}

// Restore verifies a backup and restores it into a fresh target data directory.
// Without Force, a non-empty target is refused. With Force, a non-empty target
// is atomically swapped aside and replaced only after full staging verification;
// failed restores leave the target untouched and remove staging state so retries
// are restartable. Successful restore appends restore.completed to the restored
// database audit log; failures append a restore.failed audit receipt beside the
// target.
func Restore(ctx context.Context, opts RestoreOptions) (RestoreResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var backupAbs, targetAbs string
	var inventoryHash string
	fail := func(err error) (RestoreResult, error) {
		err = wrapBackupError(err)
		if targetAuditSafe(targetAbs) {
			recordRestoreFailure(targetAbs, backupAbs, inventoryHash, opts.Force, err, now)
		}
		return RestoreResult{}, err
	}
	if strings.TrimSpace(opts.BackupDir) == "" || strings.TrimSpace(opts.DataDir) == "" {
		return fail(backupError("restore_invalid_target", "backup directory and target data directory are required", nil))
	}
	var err error
	backupAbs, err = filepath.Abs(opts.BackupDir)
	if err != nil {
		return fail(backupError("backup_manifest_invalid", "resolve backup directory failed", nil))
	}
	targetAbs, err = filepath.Abs(opts.DataDir)
	if err != nil {
		return fail(backupError("restore_invalid_target", "resolve target data directory failed", nil))
	}
	if !targetAuditSafe(targetAbs) {
		return fail(backupError("restore_target_unsafe", "target data directory is unsafe", nil))
	}
	if pathsOverlap(backupAbs, targetAbs) {
		return fail(backupError("restore_target_unsafe", "backup and target directories must not overlap", nil))
	}

	targetExists := false
	targetNonEmpty := false
	if info, statErr := os.Lstat(targetAbs); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fail(backupError("restore_target_unsafe", "target exists and is not a plain directory", nil))
		}
		targetExists = true
		entries, readErr := os.ReadDir(targetAbs)
		if readErr != nil {
			return fail(backupError("restore_target_unsafe", "target directory could not be read", nil))
		}
		targetNonEmpty = len(entries) > 0
		if targetNonEmpty && !opts.Force {
			return fail(backupError("restore_target_not_empty", "target data directory is not empty; use force to replace explicitly", map[string]any{"force": false}))
		}
	} else if !os.IsNotExist(statErr) {
		return fail(backupError("restore_target_unsafe", "target directory could not be inspected", nil))
	}

	manifest, err := verifyBackupDirectory(ctx, backupAbs)
	if err != nil {
		return fail(err)
	}
	inventoryHash = manifest.InventoryHash

	parent := filepath.Dir(targetAbs)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fail(backupError("restore_write_failed", "create target parent directory failed", nil))
	}
	staging := targetAbs + ".restore-staging"
	_ = os.RemoveAll(staging)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return fail(backupError("restore_write_failed", "create restore staging directory failed", nil))
	}
	stagingActive := true
	defer func() {
		if stagingActive {
			_ = os.RemoveAll(staging)
		}
	}()

	// Database snapshot.
	if err := copyFileWithDigest(ctx, filepath.Join(backupAbs, filepath.FromSlash(manifest.Database.Path)),
		filepath.Join(staging, "pdm.db"), manifest.Database.SHA256, manifest.Database.SizeBytes, 0o644); err != nil {
		return fail(backupError("restore_write_failed", "restore database snapshot failed", map[string]any{"component": "database"}))
	}
	// Optional local secret keys.
	for _, key := range manifest.Keys {
		if !validBackupRelativePath(key.Name, false) || strings.Contains(key.Name, "/") {
			return fail(backupError("backup_manifest_invalid", "key name is invalid", map[string]any{"name": key.Name}))
		}
		src := filepath.Join(backupAbs, filepath.FromSlash(key.Path))
		dst := filepath.Join(staging, key.Name)
		if err := copyFileWithDigest(ctx, src, dst, key.SHA256, key.SizeBytes, 0o600); err != nil {
			return fail(backupError("restore_write_failed", "restore key file failed", map[string]any{"name": key.Name}))
		}
	}
	// Bare Git repositories with exact inventory, ref, and fsck verification.
	for _, repo := range manifest.Repositories {
		repoDir := filepath.Join(staging, filepath.FromSlash(repo.Path))
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			return fail(backupError("restore_write_failed", "create restored git repository directory failed", map[string]any{"repo_id": repo.ID}))
		}
		for _, dir := range repo.Directories {
			if err := os.MkdirAll(filepath.Join(repoDir, filepath.FromSlash(dir)), 0o755); err != nil {
				return fail(backupError("restore_write_failed", "create restored git directory failed", map[string]any{"repo_id": repo.ID, "path": dir}))
			}
		}
		for _, file := range repo.Files {
			src := filepath.Join(backupAbs, filepath.FromSlash(repo.Path), filepath.FromSlash(file.Path))
			dst := filepath.Join(repoDir, filepath.FromSlash(file.Path))
			if err := copyFileWithDigest(ctx, src, dst, file.SHA256, file.SizeBytes, 0o644); err != nil {
				return fail(backupError("restore_write_failed", "restore git file failed", map[string]any{"repo_id": repo.ID, "path": file.Path}))
			}
		}
		if err := verifyRepositoryDirectory(ctx, repoDir, repo); err != nil {
			return fail(backupError("restore_verification_failed", "restored git repository failed verification", map[string]any{"component": "git", "repo_id": repo.ID}))
		}
	}
	if manifest.ServerConfig != nil {
		inventory := *manifest.ServerConfig
		repoDir := filepath.Join(staging, filepath.FromSlash(inventory.Path))
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			return fail(backupError("restore_write_failed", "create restored server settings repository directory failed", map[string]any{"component": "server_config"}))
		}
		for _, dir := range inventory.Directories {
			if err := os.MkdirAll(filepath.Join(repoDir, filepath.FromSlash(dir)), 0o755); err != nil {
				return fail(backupError("restore_write_failed", "create restored server settings directory failed", map[string]any{"component": "server_config", "path": dir}))
			}
		}
		for _, file := range inventory.Files {
			src := filepath.Join(backupAbs, filepath.FromSlash(inventory.Path), filepath.FromSlash(file.Path))
			dst := filepath.Join(repoDir, filepath.FromSlash(file.Path))
			if err := copyFileWithDigest(ctx, src, dst, file.SHA256, file.SizeBytes, 0o644); err != nil {
				return fail(backupError("restore_write_failed", "restore server settings file failed", map[string]any{"component": "server_config", "path": file.Path}))
			}
		}
		if err := verifyServerConfigDirectory(ctx, repoDir, inventory); err != nil {
			return fail(backupError("restore_verification_failed", "restored server settings repository failed verification", map[string]any{"component": "server_config"}))
		}
	}
	// Object storage through the configured ObjectStorage adapter.
	var targetStore objstore.Store
	if opts.ObjectStore != nil {
		targetStore = opts.ObjectStore(staging)
	} else {
		targetStore = objstore.NewLocal(filepath.Join(staging, "objects"))
	}
	for _, object := range manifest.Objects {
		src := filepath.Join(backupAbs, filepath.FromSlash(object.Path))
		file, err := os.Open(src)
		if err != nil {
			return fail(backupError("backup_object_missing", "backup object file is missing", map[string]any{"sha256": object.SHA256}))
		}
		info, putErr := targetStore.Put(ctx, object.SHA256, file)
		file.Close()
		if putErr != nil || info.SizeBytes != object.SizeBytes {
			return fail(backupError("restore_write_failed", "restore object failed", map[string]any{"component": "object", "sha256": object.SHA256}))
		}
	}
	if err := verifyObjectStoreObjects(ctx, targetStore, manifest.Objects); err != nil {
		return fail(err)
	}

	// Verify the fully restored staging data directory before swapping.
	if err := verifyDatabaseForManifest(ctx, filepath.Join(staging, "pdm.db"), manifest); err != nil {
		return fail(backupError("restore_verification_failed", "restored database failed verification", map[string]any{"component": "database"}))
	}
	for _, key := range manifest.Keys {
		keyPath := filepath.Join(staging, key.Name)
		info, statErr := os.Stat(keyPath)
		if statErr != nil || !info.Mode().IsRegular() || info.Size() != key.SizeBytes {
			return fail(backupError("restore_verification_failed", "restored key file failed verification", map[string]any{"component": "key", "name": key.Name}))
		}
		sha, size, err := fileDigestAndSize(keyPath)
		if err != nil || size != key.SizeBytes || sha != key.SHA256 {
			return fail(backupError("restore_verification_failed", "restored key file failed verification", map[string]any{"component": "key", "name": key.Name}))
		}
	}
	// Restored Git directories are verified above; verify DB repository rows vs
	// manifest again via verifyDatabaseForManifest. Now swap atomically.
	previous := ""
	if targetExists {
		if targetNonEmpty {
			previous = targetAbs + ".restore-previous"
			_ = os.RemoveAll(previous)
			if err := os.Rename(targetAbs, previous); err != nil {
				return fail(backupError("restore_target_swap_failed", "move existing target directory aside failed", nil))
			}
		} else {
			if err := os.Remove(targetAbs); err != nil {
				return fail(backupError("restore_target_swap_failed", "remove empty target directory failed", nil))
			}
		}
	}
	if err := os.Rename(staging, targetAbs); err != nil {
		if previous != "" {
			_ = os.Rename(previous, targetAbs)
		} else if targetExists {
			_ = os.MkdirAll(targetAbs, 0o755)
		}
		return fail(backupError("restore_target_swap_failed", "promote restored data directory failed", nil))
	}
	stagingActive = false
	if previous != "" {
		_ = os.RemoveAll(previous)
	}

	if err := appendRestoredDatabaseAudit(ctx, filepath.Join(targetAbs, "pdm.db"), manifest.InventoryHash, manifest.Database.SHA256,
		len(manifest.Objects), len(manifest.Repositories), targetNonEmpty && opts.Force, now); err != nil {
		return fail(backupError("restore_audit_failed", "restored database audit evidence could not be recorded", nil))
	}
	auditPath := restoreAuditSidecarPath(targetAbs)
	_ = appendAuditLine(auditPath, backupAuditRecord{
		Action: "restore.completed", InventoryHash: manifest.InventoryHash,
		DatabaseSHA: manifest.Database.SHA256, ObjectCount: len(manifest.Objects),
		RepositoryCount: len(manifest.Repositories), KeyCount: len(manifest.Keys),
		Forced: targetNonEmpty && opts.Force, CreatedAt: now.UTC().Format(time.RFC3339Nano),
	})
	return RestoreResult{
		DataDir: targetAbs, Manifest: manifest, Forced: targetNonEmpty && opts.Force, AuditLog: auditPath,
	}, nil
}
