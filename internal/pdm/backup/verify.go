package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
)

func verifyObjectsDirectory(backupDir string, objects []ObjectInventory) (map[string]int64, error) {
	sizes := make(map[string]int64, len(objects))
	for _, object := range objects {
		path := filepath.Join(backupDir, filepath.FromSlash(object.Path))
		info, err := os.Stat(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, backupError("backup_object_missing", "backup object file is missing", map[string]any{"sha256": object.SHA256})
			}
			return nil, backupError("backup_object_corrupt", "backup object file could not be inspected", map[string]any{"sha256": object.SHA256})
		}
		if !info.Mode().IsRegular() || info.Size() != object.SizeBytes {
			return nil, backupError("backup_object_corrupt", "backup object size does not match inventory", map[string]any{
				"sha256": object.SHA256, "expected": object.SizeBytes, "actual": info.Size(),
			})
		}
		if err := verifyPayloadFile(backupDir, object.Path, object.SHA256, object.SizeBytes); err != nil {
			return nil, backupError("backup_object_corrupt", "backup object content failed integrity verification", map[string]any{"sha256": object.SHA256})
		}
		sizes[object.SHA256] = object.SizeBytes
	}
	return sizes, nil
}

func verifyRepositoryDirectory(ctx context.Context, repoDir string, inventory RepositoryInventory) error {
	return verifyBareInventory(ctx, repoDir, inventory.Directories, inventory.Files, inventory.Refs,
		map[string]any{"repo_id": inventory.ID})
}

func verifyServerConfigDirectory(ctx context.Context, repoDir string, inventory ServerConfigInventory) error {
	return verifyBareInventory(ctx, repoDir, inventory.Directories, inventory.Files, inventory.Refs,
		map[string]any{"component": "server_config"})
}

func verifyBareInventory(ctx context.Context, repoDir string, directories []string, files []FileInventory, refs []gitstore.GitRef, details map[string]any) error {
	withDetail := func(key string, value any) map[string]any {
		copied := make(map[string]any, len(details)+1)
		for k, v := range details {
			copied[k] = v
		}
		copied[key] = value
		return copied
	}
	info, err := os.Stat(repoDir)
	if err != nil {
		if os.IsNotExist(err) {
			return backupError("backup_git_missing", "backup bare git repository is missing", details)
		}
		return backupError("backup_git_corrupt", "backup bare git repository could not be inspected", details)
	}
	if !info.IsDir() {
		return backupError("backup_git_corrupt", "backup bare git path is not a directory", details)
	}
	expectedDirs := make(map[string]struct{}, len(directories))
	for _, dir := range directories {
		expectedDirs[dir] = struct{}{}
	}
	expectedFiles := make(map[string]FileInventory, len(files))
	for _, file := range files {
		expectedFiles[file.Path] = file
	}
	currentDirs := make([]string, 0)
	currentFiles := make([]string, 0)
	err = filepath.WalkDir(repoDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == repoDir {
			return nil
		}
		relative, err := filepath.Rel(repoDir, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(relative)
		if entry.Type()&os.ModeSymlink != 0 {
			return backupError("backup_git_corrupt", "backup git repository contains symlink", withDetail("path", relSlash))
		}
		if entry.IsDir() {
			if _, ok := expectedDirs[relSlash]; !ok {
				return backupError("backup_git_corrupt", "backup git repository contains unexpected directory", withDetail("path", relSlash))
			}
			currentDirs = append(currentDirs, relSlash)
			return nil
		}
		if !entry.Type().IsRegular() {
			return backupError("backup_git_corrupt", "backup git repository contains unsupported file", withDetail("path", relSlash))
		}
		expected, ok := expectedFiles[relSlash]
		if !ok {
			return backupError("backup_git_corrupt", "backup git repository contains unexpected file", withDetail("path", relSlash))
		}
		fileInfo, err := entry.Info()
		if err != nil {
			return backupError("backup_git_corrupt", "backup git file could not be inspected", withDetail("path", relSlash))
		}
		if fileInfo.Size() != expected.SizeBytes {
			return backupError("backup_git_corrupt", "backup git file size mismatch", withDetail("path", relSlash))
		}
		sha, size, err := fileDigestAndSize(path)
		if err != nil || size != expected.SizeBytes || sha != expected.SHA256 {
			return backupError("backup_git_corrupt", "backup git file content failed integrity verification", withDetail("path", relSlash))
		}
		currentFiles = append(currentFiles, relSlash)
		return nil
	})
	if err != nil {
		var domainErr *model.Error
		if errors.As(err, &domainErr) {
			return err
		}
		return backupError("backup_git_corrupt", "backup git repository could not be verified", details)
	}
	sort.Strings(currentDirs)
	sort.Strings(currentFiles)
	manifestDirList := append([]string(nil), directories...)
	manifestFileList := make([]string, 0, len(files))
	for _, file := range files {
		manifestFileList = append(manifestFileList, file.Path)
	}
	if !reflect.DeepEqual(currentDirs, manifestDirList) || !reflect.DeepEqual(currentFiles, manifestFileList) {
		return backupError("backup_git_corrupt", "backup git repository inventory does not match manifest", details)
	}
	listedRefs, err := gitstore.ListRefs(ctx, repoDir)
	if err != nil {
		return backupError("backup_git_ref_mismatch", "backup git refs could not be listed", details)
	}
	if !reflect.DeepEqual(listedRefs, refs) {
		return backupError("backup_git_ref_mismatch", "backup git refs do not match manifest", details)
	}
	if err := gitstore.FSCK(ctx, repoDir); err != nil {
		return backupError("backup_git_corrupt", "backup git fsck failed", details)
	}
	return nil
}

func verifyKeysDirectory(backupDir string, keys []KeyInventory) error {
	for _, key := range keys {
		err := verifyPayloadFile(backupDir, key.Path, key.SHA256, key.SizeBytes)
		if err == nil {
			continue
		}
		if os.IsNotExist(err) {
			return backupError("backup_key_missing", "backup key file is missing", map[string]any{"name": key.Name})
		}
		return backupError("backup_key_corrupt", "backup key file failed integrity verification", map[string]any{"name": key.Name})
	}
	return nil
}

func verifyDatabaseForManifest(ctx context.Context, dbPath string, manifest Manifest) error {
	inventory, repos, references, err := inventoryDatabase(ctx, dbPath, manifest.Database.Path, true)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(inventory, manifest.Database) {
		return backupError("backup_integrity_failed", "database snapshot does not match manifest database inventory", map[string]any{
			"expected_sha256": manifest.Database.SHA256, "actual_sha256": inventory.SHA256,
		})
	}
	if err := verifyManifestRepositories(repos, manifest.Repositories); err != nil {
		return err
	}
	objectSizes := make(map[string]int64, len(manifest.Objects))
	for _, object := range manifest.Objects {
		objectSizes[object.SHA256] = object.SizeBytes
	}
	return validateObjectReferences(references, objectSizes)
}

func verifyBackupDirectory(ctx context.Context, backupDir string) (Manifest, error) {
	manifest, err := ReadManifest(backupDir)
	if err != nil {
		return Manifest{}, err
	}
	dbPath := filepath.Join(backupDir, filepath.FromSlash(manifest.Database.Path))
	if _, err := os.Stat(dbPath); err != nil {
		if os.IsNotExist(err) {
			return Manifest{}, backupError("backup_database_missing", "backup database snapshot is missing", nil)
		}
		return Manifest{}, backupError("backup_database_corrupt", "backup database snapshot could not be inspected", nil)
	}
	if err := verifyPayloadFile(backupDir, manifest.Database.Path, manifest.Database.SHA256, manifest.Database.SizeBytes); err != nil {
		if os.IsNotExist(err) {
			return Manifest{}, backupError("backup_database_missing", "backup database snapshot is missing", nil)
		}
		return Manifest{}, backupError("backup_database_corrupt", "backup database snapshot failed integrity verification", nil)
	}
	if err := verifyDatabaseForManifest(ctx, dbPath, manifest); err != nil {
		return Manifest{}, err
	}
	if _, err := verifyObjectsDirectory(backupDir, manifest.Objects); err != nil {
		return Manifest{}, err
	}
	for _, repo := range manifest.Repositories {
		repoDir := filepath.Join(backupDir, filepath.FromSlash(repo.Path))
		if err := verifyRepositoryDirectory(ctx, repoDir, repo); err != nil {
			return Manifest{}, err
		}
	}
	serverConfigDir := filepath.Join(backupDir, serverConfigBackupPath)
	if manifest.ServerConfig == nil {
		if _, statErr := os.Lstat(serverConfigDir); statErr == nil {
			return Manifest{}, backupError("backup_integrity_failed", "backup contains server-config.git not listed in manifest", map[string]any{"component": "server_config"})
		} else if !os.IsNotExist(statErr) {
			return Manifest{}, backupError("backup_git_corrupt", "backup server-config.git could not be inspected", map[string]any{"component": "server_config"})
		}
	} else if err := verifyServerConfigDirectory(ctx, serverConfigDir, *manifest.ServerConfig); err != nil {
		return Manifest{}, err
	}
	if err := verifyKeysDirectory(backupDir, manifest.Keys); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

// Verify performs complete integrity verification of a backup directory.
func Verify(ctx context.Context, opts VerifyOptions) (VerifyResult, error) {
	if opts.BackupDir == "" {
		return VerifyResult{}, backupError("backup_manifest_missing", "backup directory is required", nil)
	}
	backupDir, err := filepath.Abs(opts.BackupDir)
	if err != nil {
		return VerifyResult{}, backupError("backup_manifest_invalid", "resolve backup directory failed", nil)
	}
	info, err := os.Stat(backupDir)
	if err != nil || !info.IsDir() {
		return VerifyResult{}, backupError("backup_manifest_missing", "backup directory does not exist", nil)
	}
	manifest, err := verifyBackupDirectory(ctx, backupDir)
	if err != nil {
		return VerifyResult{}, err
	}
	return VerifyResult{Valid: true, Manifest: manifest}, nil
}
