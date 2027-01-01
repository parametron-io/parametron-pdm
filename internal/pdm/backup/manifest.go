package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
)

const (
	FormatName    = "parametron-pdm-hybrid-backup"
	FormatVersion = "1"
	ManifestFile  = "manifest.json"

	serverConfigBackupPath = "server-config.git"
)

var backupDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Manifest is the deterministic backup inventory.
type Manifest struct {
	Format        string                 `json:"format"`
	FormatVersion string                 `json:"format_version"`
	InventoryHash string                 `json:"inventory_hash"`
	Database      DatabaseInventory      `json:"database"`
	Objects       []ObjectInventory      `json:"objects"`
	Repositories  []RepositoryInventory  `json:"repositories"`
	ServerConfig  *ServerConfigInventory `json:"server_config,omitempty"`
	Keys          []KeyInventory         `json:"keys"`
}

// ServerConfigInventory describes the optional copied server settings bare Git
// repository (which has no database row).
type ServerConfigInventory struct {
	Path        string            `json:"path"`
	Refs        []gitstore.GitRef `json:"refs"`
	Directories []string          `json:"directories"`
	Files       []FileInventory   `json:"files"`
}

// DatabaseInventory describes the consistent SQLite snapshot.
type DatabaseInventory struct {
	Path             string           `json:"path"`
	SHA256           string           `json:"sha256"`
	SizeBytes        int64            `json:"size_bytes"`
	SchemaMigrations []string         `json:"schema_migrations"`
	Tables           []TableInventory `json:"tables"`
}

// TableInventory is one durable table row count.
type TableInventory struct {
	Name string `json:"name"`
	Rows int64  `json:"rows"`
}

// ObjectInventory is one content-addressed object copy.
type ObjectInventory struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

// RepositoryInventory describes one copied bare Git repository.
type RepositoryInventory struct {
	ID            int64             `json:"id"`
	ProjectID     int64             `json:"project_id"`
	Slug          string            `json:"slug"`
	DefaultBranch string            `json:"default_branch"`
	Path          string            `json:"path"`
	Refs          []gitstore.GitRef `json:"refs"`
	Directories   []string          `json:"directories"`
	Files         []FileInventory   `json:"files"`
}

// FileInventory is one regular file copy hash/size.
type FileInventory struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

// KeyInventory is one copied local secret key file.
type KeyInventory struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

func backupError(code, message string, details map[string]any) error {
	if details == nil {
		details = map[string]any{}
	}
	return model.NewErrorWithDetails(code, message, details)
}

func wrapBackupError(err error) error {
	if err == nil {
		return nil
	}
	if isNotEnoughSpaceError(err) {
		return backupError("not_enough_space", "not enough free space to write backup", nil)
	}
	var domainErr *model.Error
	if errors.As(err, &domainErr) {
		return err
	}
	return backupError("backup_operation_failed", "backup operation failed", nil)
}

// ComputeInventoryHash returns the SHA-256 of canonical manifest JSON without inventory_hash.
func ComputeInventoryHash(manifest Manifest) (string, error) {
	copied := manifest
	copied.InventoryHash = ""
	data, err := json.Marshal(copied)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// WriteManifest writes canonical indented manifest JSON with newline.
func WriteManifest(path string, manifest Manifest) error {
	hash, err := ComputeInventoryHash(manifest)
	if err != nil {
		return err
	}
	manifest.InventoryHash = hash
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	return nil
}

// ReadManifest parses and validates manifest.json, including inventory hash.
func ReadManifest(backupDir string) (Manifest, error) {
	path := filepath.Join(backupDir, ManifestFile)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Manifest{}, backupError("backup_manifest_missing", "backup manifest is missing", map[string]any{"path": ManifestFile})
		}
		return Manifest{}, backupError("backup_manifest_invalid", "backup manifest could not be read", nil)
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, backupError("backup_manifest_invalid", "backup manifest is not valid JSON", nil)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return Manifest{}, backupError("backup_manifest_invalid", "backup manifest has trailing content", nil)
	}
	if manifest.Format != FormatName || manifest.FormatVersion != FormatVersion {
		return Manifest{}, backupError("backup_manifest_invalid", "unsupported backup format or version", map[string]any{
			"format": manifest.Format, "format_version": manifest.FormatVersion,
		})
	}
	expectedHash, err := ComputeInventoryHash(manifest)
	if err != nil || manifest.InventoryHash != expectedHash {
		return Manifest{}, backupError("backup_inventory_mismatch", "backup manifest inventory hash does not match contents", map[string]any{
			"expected": expectedHash, "actual": manifest.InventoryHash,
		})
	}
	if err := ValidateManifest(manifest); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

func validBackupRelativePath(value string, allowDot bool) bool {
	if value == "" || value != strings.TrimSpace(value) || strings.HasPrefix(value, "/") ||
		strings.Contains(value, "\\") || strings.ContainsRune(value, 0) {
		return false
	}
	if value == "." {
		return allowDot
	}
	parts := strings.Split(value, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// ValidateManifest validates shape, deterministic ordering, paths, and hash format.
func ValidateManifest(manifest Manifest) error {
	if manifest.Format != FormatName || manifest.FormatVersion != FormatVersion {
		return backupError("backup_manifest_invalid", "unsupported backup format or version", nil)
	}
	if !backupDigestPattern.MatchString(manifest.InventoryHash) {
		return backupError("backup_manifest_invalid", "manifest inventory_hash must be a SHA-256 digest", nil)
	}
	database := manifest.Database
	if !validBackupRelativePath(database.Path, false) || !strings.HasPrefix(database.Path, "database/") {
		return backupError("backup_manifest_invalid", "database path is invalid", map[string]any{"path": database.Path})
	}
	if !backupDigestPattern.MatchString(database.SHA256) || database.SizeBytes < 0 {
		return backupError("backup_manifest_invalid", "database inventory hash/size is invalid", nil)
	}
	if len(database.SchemaMigrations) == 0 || !sort.StringsAreSorted(database.SchemaMigrations) {
		return backupError("backup_manifest_invalid", "schema_migrations inventory must be non-empty and sorted", nil)
	}
	for i, version := range database.SchemaMigrations {
		if strings.TrimSpace(version) == "" || (i > 0 && database.SchemaMigrations[i-1] == version) {
			return backupError("backup_manifest_invalid", "schema_migrations inventory has invalid entries", nil)
		}
	}
	if len(database.Tables) == 0 || !sort.SliceIsSorted(database.Tables, func(i, j int) bool { return database.Tables[i].Name < database.Tables[j].Name }) {
		return backupError("backup_manifest_invalid", "database table inventory must be non-empty and sorted", nil)
	}
	for i, table := range database.Tables {
		if strings.TrimSpace(table.Name) == "" || table.Rows < 0 || (i > 0 && database.Tables[i-1].Name == table.Name) {
			return backupError("backup_manifest_invalid", "database table inventory has invalid entries", nil)
		}
	}
	seenObjects := map[string]struct{}{}
	for i, object := range manifest.Objects {
		if !backupDigestPattern.MatchString(object.SHA256) || object.SizeBytes < 0 ||
			object.Path != "objects/"+object.SHA256[:2]+"/"+object.SHA256 || !validBackupRelativePath(object.Path, false) {
			return backupError("backup_manifest_invalid", "object inventory entry is invalid", map[string]any{"path": object.Path})
		}
		if _, exists := seenObjects[object.SHA256]; exists {
			return backupError("backup_manifest_invalid", "duplicate object inventory entry", map[string]any{"sha256": object.SHA256})
		}
		if i > 0 && manifest.Objects[i-1].SHA256 >= object.SHA256 {
			return backupError("backup_manifest_invalid", "object inventory must be sorted by sha256", nil)
		}
		seenObjects[object.SHA256] = struct{}{}
	}
	seenRepoIDs := map[int64]struct{}{}
	for i, repo := range manifest.Repositories {
		if repo.ID <= 0 || repo.ProjectID <= 0 || strings.TrimSpace(repo.Slug) == "" ||
			strings.TrimSpace(repo.DefaultBranch) == "" || repo.Path != fmt.Sprintf("git/%d.git", repo.ID) ||
			!validBackupRelativePath(repo.Path, false) {
			return backupError("backup_manifest_invalid", "repository inventory entry is invalid", map[string]any{"repo_id": repo.ID})
		}
		if _, exists := seenRepoIDs[repo.ID]; exists || (i > 0 && manifest.Repositories[i-1].ID >= repo.ID) {
			return backupError("backup_manifest_invalid", "repository inventory ids must be unique and sorted", nil)
		}
		seenRepoIDs[repo.ID] = struct{}{}
		if !sort.SliceIsSorted(repo.Refs, func(a, b int) bool { return repo.Refs[a].Name < repo.Refs[b].Name }) {
			return backupError("backup_manifest_invalid", "repository refs must be sorted", map[string]any{"repo_id": repo.ID})
		}
		for j, ref := range repo.Refs {
			if !strings.HasPrefix(ref.Name, "refs/") || !backupObjectIDPattern.MatchString(ref.Object) ||
				(j > 0 && repo.Refs[j-1].Name == ref.Name) {
				return backupError("backup_manifest_invalid", "repository ref inventory is invalid", map[string]any{"repo_id": repo.ID})
			}
		}
		if !sort.StringsAreSorted(repo.Directories) {
			return backupError("backup_manifest_invalid", "repository directories must be sorted", map[string]any{"repo_id": repo.ID})
		}
		for j, dir := range repo.Directories {
			if !validBackupRelativePath(dir, false) || (j > 0 && repo.Directories[j-1] == dir) {
				return backupError("backup_manifest_invalid", "repository directory inventory is invalid", map[string]any{"repo_id": repo.ID})
			}
		}
		if !sort.SliceIsSorted(repo.Files, func(a, b int) bool { return repo.Files[a].Path < repo.Files[b].Path }) {
			return backupError("backup_manifest_invalid", "repository files must be sorted", map[string]any{"repo_id": repo.ID})
		}
		for j, file := range repo.Files {
			if !validBackupRelativePath(file.Path, false) || !backupDigestPattern.MatchString(file.SHA256) ||
				file.SizeBytes < 0 || (j > 0 && repo.Files[j-1].Path >= file.Path) {
				return backupError("backup_manifest_invalid", "repository file inventory is invalid", map[string]any{"repo_id": repo.ID, "path": file.Path})
			}
		}
	}
	if sc := manifest.ServerConfig; sc != nil {
		if sc.Path != serverConfigBackupPath || !validBackupRelativePath(sc.Path, false) {
			return backupError("backup_manifest_invalid", "server config inventory entry is invalid", map[string]any{"path": sc.Path})
		}
		if !sort.SliceIsSorted(sc.Refs, func(a, b int) bool { return sc.Refs[a].Name < sc.Refs[b].Name }) {
			return backupError("backup_manifest_invalid", "server config refs must be sorted", nil)
		}
		for j, ref := range sc.Refs {
			if !strings.HasPrefix(ref.Name, "refs/") || !backupObjectIDPattern.MatchString(ref.Object) ||
				(j > 0 && sc.Refs[j-1].Name == ref.Name) {
				return backupError("backup_manifest_invalid", "server config ref inventory is invalid", nil)
			}
		}
		if !sort.StringsAreSorted(sc.Directories) {
			return backupError("backup_manifest_invalid", "server config directories must be sorted", nil)
		}
		for j, dir := range sc.Directories {
			if !validBackupRelativePath(dir, false) || (j > 0 && sc.Directories[j-1] == dir) {
				return backupError("backup_manifest_invalid", "server config directory inventory is invalid", map[string]any{"path": dir})
			}
		}
		if !sort.SliceIsSorted(sc.Files, func(a, b int) bool { return sc.Files[a].Path < sc.Files[b].Path }) {
			return backupError("backup_manifest_invalid", "server config files must be sorted", nil)
		}
		for j, file := range sc.Files {
			if !validBackupRelativePath(file.Path, false) || !backupDigestPattern.MatchString(file.SHA256) ||
				file.SizeBytes < 0 || (j > 0 && sc.Files[j-1].Path >= file.Path) {
				return backupError("backup_manifest_invalid", "server config file inventory is invalid", map[string]any{"path": file.Path})
			}
		}
	}
	if !sort.SliceIsSorted(manifest.Keys, func(a, b int) bool { return manifest.Keys[a].Name < manifest.Keys[b].Name }) {
		return backupError("backup_manifest_invalid", "key inventory must be sorted", nil)
	}
	for i, key := range manifest.Keys {
		if !validBackupRelativePath(key.Name, false) || strings.Contains(key.Name, "/") ||
			key.Path != "keys/"+key.Name || !validBackupRelativePath(key.Path, false) ||
			!backupDigestPattern.MatchString(key.SHA256) || key.SizeBytes < 0 ||
			(i > 0 && manifest.Keys[i-1].Name == key.Name) {
			return backupError("backup_manifest_invalid", "key inventory is invalid", map[string]any{"name": key.Name})
		}
	}
	return nil
}

var backupObjectIDPattern = regexp.MustCompile(`^[0-9a-f]{40}(?:[0-9a-f]{24})?$`)
