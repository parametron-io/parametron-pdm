// Package serverconfig owns the versioned server-wide settings stored in the
// bare Git repository <data-dir>/server-config.git.
package serverconfig

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
)

const (
	// RepoDirName is the server settings repository directory under data-dir.
	RepoDirName = "server-config.git"
	// SettingsFile is the settings document path in the repository.
	SettingsFile = "server.yaml"
	// LogoPNGFile and LogoJPEGFile are the only accepted logo paths.
	LogoPNGFile  = "logo.png"
	LogoJPEGFile = "logo.jpg"
	// MaxLogoBytes bounds the decoded logo size.
	MaxLogoBytes = 1 << 20
	// MaxLogoDimension bounds logo width and height before full decoding.
	MaxLogoDimension = 4096

	// CurrentVersion is the only supported server.yaml schema version.
	CurrentVersion = 1
	// DefaultApprovals is the built-in project approval default.
	DefaultApprovals = 1
	// DefaultStorageLimitGB is the built-in new-project storage limit in GiB.
	DefaultStorageLimitGB int64 = 20
	// DefaultMaxRepositories is the built-in new-project repository limit.
	DefaultMaxRepositories int64 = 50
	// DefaultUserRole is the built-in new-user server role.
	DefaultUserRole = model.RoleMember
	// DefaultMaxProjects is the built-in per-manager project limit.
	DefaultMaxProjects int64 = 5
	// BytesPerGB is the canonical GiB byte conversion (1024^3).
	BytesPerGB int64 = 1 << 30
)

// Limit is an optional positive integer limit. Set=false means the key was
// omitted (use the built-in default); Set=true with Value=nil means explicit
// "none" (no limit).
type Limit struct {
	Set   bool
	Value *int64
}

func int64Pointer(value int64) *int64 {
	return &value
}

func parseYAMLLimit(node *yaml.Node) (Limit, error) {
	if node == nil || node.Kind == 0 {
		return Limit{}, nil
	}
	if node.Kind != yaml.ScalarNode {
		return Limit{}, errors.New("limit must be an integer or none")
	}
	if node.Tag == "!!str" && node.Value == "none" {
		return Limit{Set: true, Value: nil}, nil
	}
	if node.Tag == "!!null" || node.Tag == "!!str" {
		return Limit{}, errors.New("limit must be an integer or none")
	}
	var value int64
	if err := node.Decode(&value); err != nil {
		return Limit{}, err
	}
	return Limit{Set: true, Value: &value}, nil
}

// Company is the optional server-wide company identity.
type Company struct {
	Name     string
	TimeZone string
}

// ProjectDefaults holds project creation defaults.
type ProjectDefaults struct {
	Approvals       int
	StorageLimitGB  Limit
	MaxRepositories Limit
}

// UserDefaults holds new-user creation defaults.
type UserDefaults struct {
	Role        model.Role
	MaxProjects Limit
}

// Defaults holds server-wide defaults.
type Defaults struct {
	Project ProjectDefaults
	User    UserDefaults
}

// Settings is the complete validated server-wide settings model.
type Settings struct {
	Company  *Company
	Defaults Defaults
}

// BuiltinSettings returns the built-in settings used before any save and when
// server.yaml cannot be read.
func BuiltinSettings() Settings {
	return Settings{Defaults: Defaults{
		Project: ProjectDefaults{
			Approvals:       DefaultApprovals,
			StorageLimitGB:  Limit{Set: true, Value: int64Pointer(DefaultStorageLimitGB)},
			MaxRepositories: Limit{Set: true, Value: int64Pointer(DefaultMaxRepositories)},
		},
		User: UserDefaults{
			Role:        DefaultUserRole,
			MaxProjects: Limit{Set: true, Value: int64Pointer(DefaultMaxProjects)},
		},
	}}
}

// Snapshot is the in-memory settings state including the current logo.
type Snapshot struct {
	Settings        Settings
	Logo            []byte
	LogoFilename    string
	LogoContentType string
}

// HasLogo reports whether a valid logo is loaded.
func (s Snapshot) HasLogo() bool {
	return len(s.Logo) > 0 && s.LogoFilename != ""
}

type logoInfo struct {
	filename    string
	contentType string
	bytes       []byte
}

// Manager caches the last valid settings in memory and serializes saves.
type Manager struct {
	dataDir string
	logger  *slog.Logger

	mu       sync.RWMutex
	snapshot Snapshot

	saveMu sync.Mutex
}

// RepoPath returns the bare repository path for dataDir.
func RepoPath(dataDir string) string {
	return filepath.Join(dataDir, RepoDirName)
}

// Load reads the current server settings from the repository at startup. It
// never fails the caller: unreadable or invalid state logs an error and falls
// back to built-in settings (or drops only an invalid logo).
func Load(ctx context.Context, dataDir string, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	manager := &Manager{
		dataDir:  dataDir,
		logger:   logger,
		snapshot: Snapshot{Settings: BuiltinSettings()},
	}
	repoDir := RepoPath(dataDir)
	if dataDir == "" {
		logger.Error("server settings directory is not configured; using built-in values")
		return manager
	}
	info, err := os.Stat(repoDir)
	if err != nil {
		if os.IsNotExist(err) {
			return manager
		}
		logger.Error("server settings repository could not be inspected; using built-in values", "error", err)
		return manager
	}
	if !info.IsDir() {
		logger.Error("server settings repository path is not a directory; using built-in values")
		return manager
	}
	entries, readErr := os.ReadDir(repoDir)
	if readErr != nil {
		logger.Error("server settings repository could not be inspected; using built-in values", "error", readErr)
		return manager
	}
	if len(entries) == 0 {
		// An empty directory left by an interrupted first creation counts as no repository.
		return manager
	}
	head, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil {
		logger.Error("server settings repository could not be read; using built-in values", "error", err)
		return manager
	}
	if !exists {
		// A repository without any commit counts as no repository.
		return manager
	}
	content, err := gitstore.FileContentAtCommit(ctx, repoDir, head, SettingsFile)
	if err != nil {
		logger.Error("server.yaml could not be read; using built-in values", "error", err)
		return manager
	}
	settings, logoFilename, err := parseServerYAML(content)
	if err != nil {
		logger.Error("server.yaml is invalid; using built-in values", "error", err)
		return manager
	}
	snapshot := Snapshot{Settings: settings}
	if logoFilename != "" {
		logoBytes, readErr := gitstore.FileContentAtCommit(ctx, repoDir, head, logoFilename)
		if readErr != nil {
			logger.Error("server logo could not be read; continuing without logo", "file", logoFilename, "error", readErr)
		} else {
			detected, validateErr := validateLogo(logoBytes)
			if validateErr != nil || detected.filename != logoFilename {
				logger.Error("server logo is invalid; continuing without logo", "file", logoFilename)
			} else {
				snapshot.Logo = detected.bytes
				snapshot.LogoFilename = detected.filename
				snapshot.LogoContentType = detected.contentType
			}
		}
	}
	manager.snapshot = snapshot
	return manager
}

// Settings returns a copy of the current in-memory settings.
func (m *Manager) Settings() Settings {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneSettings(m.snapshot.Settings)
}

// Snapshot returns a copy of the current in-memory settings and logo state.
func (m *Manager) Snapshot() Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	copied := m.snapshot
	copied.Settings = cloneSettings(m.snapshot.Settings)
	copied.Logo = append([]byte(nil), m.snapshot.Logo...)
	return copied
}

func cloneLimit(limit Limit) Limit {
	if limit.Value == nil {
		return Limit{Set: limit.Set}
	}
	value := *limit.Value
	return Limit{Set: limit.Set, Value: &value}
}

func cloneSettings(settings Settings) Settings {
	cloned := settings
	if settings.Company != nil {
		company := *settings.Company
		cloned.Company = &company
	}
	cloned.Defaults.Project.StorageLimitGB = cloneLimit(settings.Defaults.Project.StorageLimitGB)
	cloned.Defaults.Project.MaxRepositories = cloneLimit(settings.Defaults.Project.MaxRepositories)
	cloned.Defaults.User.MaxProjects = cloneLimit(settings.Defaults.User.MaxProjects)
	return cloned
}

// ValidateSettings validates and normalizes settings without touching storage.
func ValidateSettings(settings Settings) (Settings, error) {
	normalized := Settings{
		Defaults: Defaults{
			Project: ProjectDefaults{Approvals: settings.Defaults.Project.Approvals},
			User:    UserDefaults{Role: settings.Defaults.User.Role},
		},
	}
	approvals := normalized.Defaults.Project.Approvals
	if approvals < 0 || approvals > 3 {
		return Settings{}, validationError("defaults.project.approvals", "defaults.project.approvals must be between 0 and 3")
	}
	storageLimit, err := validateLimit(
		"defaults.project.storage_limit_gb", settings.Defaults.Project.StorageLimitGB, DefaultStorageLimitGB,
	)
	if err != nil {
		return Settings{}, err
	}
	if storageLimit.Value != nil && *storageLimit.Value > math.MaxInt64/BytesPerGB {
		return Settings{}, validationError("defaults.project.storage_limit_gb", "defaults.project.storage_limit_gb is too large")
	}
	normalized.Defaults.Project.StorageLimitGB = storageLimit
	maxRepositories, err := validateLimit(
		"defaults.project.max_repositories", settings.Defaults.Project.MaxRepositories, DefaultMaxRepositories,
	)
	if err != nil {
		return Settings{}, err
	}
	normalized.Defaults.Project.MaxRepositories = maxRepositories
	role := settings.Defaults.User.Role
	if role == "" {
		role = DefaultUserRole
	}
	if role != model.RoleMember && role != model.RoleManager {
		return Settings{}, validationError("defaults.user.role", "defaults.user.role must be member or manager")
	}
	normalized.Defaults.User.Role = role
	maxProjects, err := validateLimit(
		"defaults.user.max_projects", settings.Defaults.User.MaxProjects, DefaultMaxProjects,
	)
	if err != nil {
		return Settings{}, err
	}
	normalized.Defaults.User.MaxProjects = maxProjects
	if settings.Company != nil {
		name := strings.TrimSpace(settings.Company.Name)
		if !validCompanyName(name) {
			return Settings{}, validationError("company.name", "company.name must be 1 to 80 characters without line breaks")
		}
		if !validTimeZone(settings.Company.TimeZone) {
			return Settings{}, validationError("company.time_zone", "company.time_zone must be a valid IANA time zone")
		}
		normalized.Company = &Company{Name: name, TimeZone: settings.Company.TimeZone}
	}
	return normalized, nil
}

func validateLimit(field string, limit Limit, defaultValue int64) (Limit, error) {
	if !limit.Set {
		return Limit{Set: true, Value: int64Pointer(defaultValue)}, nil
	}
	if limit.Value == nil {
		return Limit{Set: true, Value: nil}, nil
	}
	if *limit.Value < 1 {
		return Limit{}, validationError(field, field+" must be 1 or more, or none")
	}
	value := *limit.Value
	return Limit{Set: true, Value: &value}, nil
}

const LogoValidationMessage = "logo must be a PNG or JPEG image of at most 1 MiB and 4096 x 4096 pixels"

// ValidateLogo validates logo bytes and returns the canonical filename/content type.
func ValidateLogo(data []byte) (filename, contentType string, err error) {
	if len(data) == 0 {
		return "", "", validationError("company.logo", LogoValidationMessage)
	}
	info, err := validateLogo(data)
	if err != nil {
		return "", "", validationError("company.logo", LogoValidationMessage)
	}
	return info.filename, info.contentType, nil
}

func validateLogo(data []byte) (logoInfo, error) {
	if len(data) == 0 || len(data) > MaxLogoBytes {
		return logoInfo{}, errors.New("logo size is out of range")
	}
	config, headerFormat, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return logoInfo{}, err
	}
	if headerFormat != "png" && headerFormat != "jpeg" {
		return logoInfo{}, errors.New("unsupported logo format")
	}
	if config.Width <= 0 || config.Height <= 0 || config.Width > MaxLogoDimension || config.Height > MaxLogoDimension {
		return logoInfo{}, errors.New("logo dimensions exceed the allowed limit")
	}
	_, decodeFormat, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return logoInfo{}, err
	}
	if decodeFormat != headerFormat {
		return logoInfo{}, errors.New("logo format mismatch")
	}
	switch decodeFormat {
	case "png":
		return logoInfo{filename: LogoPNGFile, contentType: "image/png", bytes: append([]byte(nil), data...)}, nil
	case "jpeg":
		return logoInfo{filename: LogoJPEGFile, contentType: "image/jpeg", bytes: append([]byte(nil), data...)}, nil
	default:
		return logoInfo{}, errors.New("unsupported logo format")
	}
}

func validCompanyName(name string) bool {
	if name == "" || utf8.RuneCountInString(name) > 80 {
		return false
	}
	for _, char := range name {
		if unicode.IsControl(char) || char == '\u2028' || char == '\u2029' {
			return false
		}
	}
	return true
}

var timeZonePattern = regexp.MustCompile(`^[A-Za-z0-9_+\-]+(?:/[A-Za-z0-9_+\-]+)*$`)

func validTimeZone(value string) bool {
	if value == "" || value == "Local" || strings.HasPrefix(value, "/") || strings.Contains(value, "..") {
		return false
	}
	if !timeZonePattern.MatchString(value) {
		return false
	}
	if _, err := time.LoadLocation(value); err != nil {
		return false
	}
	return true
}

func validationError(field, message string) error {
	return model.NewErrorWithDetails("invalid_request", message, map[string]any{"field": field})
}

func (m *Manager) newTempRepoPath() (string, error) {
	for attempt := 0; attempt < 10; attempt++ {
		buf := make([]byte, 8)
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		path := filepath.Join(m.dataDir, fmt.Sprintf("%s.tmp-%s", RepoDirName, hex.EncodeToString(buf)))
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			return path, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", errors.New("could not allocate temporary repository path")
}

// Save validates the complete new settings and logo, then writes exactly one
// commit authored by actor to branch main and updates the in-memory snapshot.
func (m *Manager) Save(ctx context.Context, actor model.User, settings Settings, logo []byte) error {
	normalized, err := ValidateSettings(settings)
	if err != nil {
		return err
	}
	if normalized.Company == nil && len(logo) > 0 {
		return validationError("company.logo", "logo requires company settings")
	}
	var logoData logoInfo
	if len(logo) > 0 {
		logoData, err = validateLogo(logo)
		if err != nil {
			return validationError("company.logo", LogoValidationMessage)
		}
	}
	authorName := strings.TrimSpace(actor.Username)
	authorEmail := strings.TrimSpace(actor.Email)
	if authorName == "" || authorEmail == "" {
		return model.NewError("invalid_request", "author username and email are required")
	}

	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	if strings.TrimSpace(m.dataDir) == "" {
		return model.NewError("storage_failed", "server settings data directory is required")
	}
	if err := os.MkdirAll(m.dataDir, 0o755); err != nil {
		return model.NewError("storage_failed", "create server settings data directory failed")
	}
	release, err := AcquireLock(ctx, m.dataDir)
	if err != nil {
		return model.NewError("storage_failed", "lock server settings failed")
	}
	defer release()

	repoDir := RepoPath(m.dataDir)
	createFresh := false
	if info, statErr := os.Stat(repoDir); statErr != nil {
		if !os.IsNotExist(statErr) {
			return model.NewError("storage_failed", "inspect server settings repository failed")
		}
		createFresh = true
	} else if !info.IsDir() {
		return model.NewError("storage_failed", "server settings repository path is not a directory")
	} else {
		entries, readErr := os.ReadDir(repoDir)
		if readErr != nil {
			return model.NewError("storage_failed", "inspect server settings repository failed")
		}
		if len(entries) == 0 {
			createFresh = true
		}
	}
	workDir := repoDir
	tempRepoDir := ""
	if createFresh {
		tempPath, tempErr := m.newTempRepoPath()
		if tempErr != nil {
			return model.NewError("storage_failed", "create temporary server settings repository path failed")
		}
		if _, err := gitstore.InitBareAt(ctx, tempPath, "main"); err != nil {
			return model.NewError("storage_failed", "initialize server settings repository failed")
		}
		tempRepoDir = tempPath
		workDir = tempPath
		defer func() {
			if tempRepoDir != "" {
				_ = os.RemoveAll(tempRepoDir)
			}
		}()
	}
	parent, exists, err := gitstore.Head(ctx, workDir, "main")
	if err != nil {
		return model.NewError("storage_failed", "read server settings repository failed")
	}
	if !exists {
		parent = ""
	}
	content, err := serializeServerYAML(normalized, logoData.filename)
	if err != nil {
		return model.NewError("storage_failed", "serialize server settings failed")
	}
	changes := make([]gitstore.CommitChange, 0, 4)
	settingsSum := sha256.Sum256(content)
	changes = append(changes, gitstore.CommitChange{
		Path: SettingsFile, Action: "add", Content: content, SHA256: hex.EncodeToString(settingsSum[:]),
	})
	if logoData.filename != "" {
		logoSum := sha256.Sum256(logoData.bytes)
		changes = append(changes, gitstore.CommitChange{
			Path: logoData.filename, Action: "add", Content: logoData.bytes, SHA256: hex.EncodeToString(logoSum[:]),
		})
	}
	if parent != "" {
		existingPaths, err := gitstore.ListTreePaths(ctx, workDir, parent)
		if err != nil {
			return model.NewError("storage_failed", "read server settings tree failed")
		}
		for _, existing := range existingPaths {
			if (existing == LogoPNGFile || existing == LogoJPEGFile) && existing != logoData.filename {
				changes = append(changes, gitstore.CommitChange{Path: existing, Action: "delete"})
			}
		}
	}
	now := time.Now().UTC()
	commitSHA, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
		RepoDir:             workDir,
		Parent:              parent,
		IdempotencyKey:      "server-settings",
		Message:             "Update server settings",
		AuthorDate:          now,
		Changes:             changes,
		AuthorName:          authorName,
		AuthorEmail:         authorEmail,
		OmitIntentTrailer:   true,
		StoreBinaryVerbatim: true,
	})
	if err != nil {
		return model.NewError("storage_failed", "construct server settings commit failed")
	}
	if err := gitstore.UpdateRefCAS(ctx, workDir, "main", commitSHA, parent); err != nil {
		return model.NewError("storage_failed", "update server settings branch failed")
	}
	if createFresh {
		if _, statErr := os.Stat(repoDir); statErr == nil {
			entries, readErr := os.ReadDir(repoDir)
			if readErr != nil || len(entries) != 0 {
				return model.NewError("storage_failed", "refusing to replace non-empty server settings path")
			}
			if err := os.Remove(repoDir); err != nil {
				return model.NewError("storage_failed", "replace empty server settings directory failed")
			}
		} else if !os.IsNotExist(statErr) {
			return model.NewError("storage_failed", "inspect server settings repository failed")
		}
		if err := os.Rename(tempRepoDir, repoDir); err != nil {
			return model.NewError("storage_failed", "promote server settings repository failed")
		}
		tempRepoDir = ""
	}
	snapshot := Snapshot{Settings: cloneSettings(normalized)}
	if logoData.filename != "" {
		snapshot.Logo = append([]byte(nil), logoData.bytes...)
		snapshot.LogoFilename = logoData.filename
		snapshot.LogoContentType = logoData.contentType
	}
	m.mu.Lock()
	m.snapshot = snapshot
	m.mu.Unlock()
	return nil
}

type yamlFile struct {
	Version  int          `yaml:"version"`
	Company  *yamlCompany `yaml:"company,omitempty"`
	Defaults yamlDefaults `yaml:"defaults"`
}

type yamlCompany struct {
	Name     string `yaml:"name"`
	Logo     string `yaml:"logo,omitempty"`
	TimeZone string `yaml:"time_zone"`
}

type yamlDefaults struct {
	Project yamlProject `yaml:"project"`
	User    yamlUser    `yaml:"user"`
}

type yamlProject struct {
	Approvals       int `yaml:"approvals"`
	StorageLimitGB  any `yaml:"storage_limit_gb"`
	MaxRepositories any `yaml:"max_repositories"`
}

type yamlUser struct {
	Role        model.Role `yaml:"role"`
	MaxProjects any        `yaml:"max_projects"`
}

func limitYAMLValue(limit Limit) any {
	if limit.Value == nil {
		return "none"
	}
	return *limit.Value
}

func serializeServerYAML(settings Settings, logoFilename string) ([]byte, error) {
	file := yamlFile{
		Version: CurrentVersion,
		Defaults: yamlDefaults{
			Project: yamlProject{
				Approvals:       settings.Defaults.Project.Approvals,
				StorageLimitGB:  limitYAMLValue(settings.Defaults.Project.StorageLimitGB),
				MaxRepositories: limitYAMLValue(settings.Defaults.Project.MaxRepositories),
			},
			User: yamlUser{
				Role:        settings.Defaults.User.Role,
				MaxProjects: limitYAMLValue(settings.Defaults.User.MaxProjects),
			},
		},
	}
	if settings.Company != nil {
		file.Company = &yamlCompany{
			Name: settings.Company.Name, TimeZone: settings.Company.TimeZone,
		}
		if logoFilename != "" {
			file.Company.Logo = logoFilename
		}
	}
	var buffer bytes.Buffer
	encoder := yaml.NewEncoder(&buffer)
	encoder.SetIndent(2)
	if err := encoder.Encode(file); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func parseServerYAML(data []byte) (Settings, string, error) {
	var raw struct {
		Version *int `yaml:"version"`
		Company *struct {
			Name     *string `yaml:"name"`
			Logo     *string `yaml:"logo"`
			TimeZone *string `yaml:"time_zone"`
		} `yaml:"company"`
		Defaults *struct {
			Project *struct {
				Approvals       *int      `yaml:"approvals"`
				StorageLimitGB  yaml.Node `yaml:"storage_limit_gb"`
				MaxRepositories yaml.Node `yaml:"max_repositories"`
			} `yaml:"project"`
			User *struct {
				Role        *string   `yaml:"role"`
				MaxProjects yaml.Node `yaml:"max_projects"`
			} `yaml:"user"`
		} `yaml:"defaults"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&raw); err != nil {
		if errors.Is(err, io.EOF) {
			return Settings{}, "", errors.New("server.yaml is empty")
		}
		return Settings{}, "", err
	}
	var trailing yaml.Node
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Settings{}, "", errors.New("server.yaml must contain a single document")
	}
	if raw.Version == nil || *raw.Version != CurrentVersion {
		return Settings{}, "", errors.New("version must be 1")
	}
	if raw.Defaults == nil || raw.Defaults.Project == nil || raw.Defaults.Project.Approvals == nil {
		return Settings{}, "", errors.New("defaults.project.approvals is required")
	}
	storageLimit, err := parseYAMLLimit(&raw.Defaults.Project.StorageLimitGB)
	if err != nil {
		return Settings{}, "", errors.New("defaults.project.storage_limit_gb must be 1 or more, or none")
	}
	maxRepositories, err := parseYAMLLimit(&raw.Defaults.Project.MaxRepositories)
	if err != nil {
		return Settings{}, "", errors.New("defaults.project.max_repositories must be 1 or more, or none")
	}
	settings := Settings{Defaults: Defaults{
		Project: ProjectDefaults{
			Approvals:       *raw.Defaults.Project.Approvals,
			StorageLimitGB:  storageLimit,
			MaxRepositories: maxRepositories,
		},
	}}
	if settings.Defaults.Project.Approvals < 0 || settings.Defaults.Project.Approvals > 3 {
		return Settings{}, "", errors.New("defaults.project.approvals must be between 0 and 3")
	}
	if raw.Defaults.User != nil {
		if raw.Defaults.User.Role != nil {
			if *raw.Defaults.User.Role == "" {
				return Settings{}, "", errors.New("defaults.user.role must be member or manager")
			}
			settings.Defaults.User.Role = model.Role(*raw.Defaults.User.Role)
		}
		maxProjects, limitErr := parseYAMLLimit(&raw.Defaults.User.MaxProjects)
		if limitErr != nil {
			return Settings{}, "", errors.New("defaults.user.max_projects must be 1 or more, or none")
		}
		settings.Defaults.User.MaxProjects = maxProjects
	}
	logoFilename := ""
	if raw.Company != nil {
		if raw.Company.Name == nil || raw.Company.TimeZone == nil {
			return Settings{}, "", errors.New("company.name and company.time_zone are required")
		}
		settings.Company = &Company{Name: *raw.Company.Name, TimeZone: *raw.Company.TimeZone}
		if raw.Company.Logo != nil {
			if *raw.Company.Logo != LogoPNGFile && *raw.Company.Logo != LogoJPEGFile {
				return Settings{}, "", errors.New("company.logo must be logo.png or logo.jpg")
			}
			logoFilename = *raw.Company.Logo
		}
	}
	normalized, err := ValidateSettings(settings)
	if err != nil {
		return Settings{}, "", err
	}
	return normalized, logoFilename, nil
}
