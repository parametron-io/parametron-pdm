// Package serverconfig owns the versioned server-wide settings stored in the
// bare Git repository <data-dir>/server-config.git.
package serverconfig

import (
	"bytes"
	"context"
	"crypto/rand"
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
	// DefaultVisibility is the built-in new-project visibility default.
	DefaultVisibility = model.VisibilityPrivate
	// DefaultAskAgain is the built-in new-project approval ask_again default.
	DefaultAskAgain = true
	// DefaultMinPasswordLength is the built-in new-user minimum password length.
	DefaultMinPasswordLength = 8
	// DefaultChangeTemporaryPassword makes new users change a temporary password by default.
	DefaultChangeTemporaryPassword = true
	// DefaultSessionHours is the built-in login session lifetime in hours.
	DefaultSessionHours = 12
	// DefaultRepositoryVisibility is the built-in new-repository visibility default.
	DefaultRepositoryVisibility = "project"
	// DefaultMainBranch is the built-in new-repository main branch default.
	DefaultMainBranch = "main"
	// DefaultMaxFileMB is the built-in new-repository maximum file size in MiB.
	DefaultMaxFileMB int64 = 500
	// DefaultDeleteMergedBranch is the built-in merged source-branch deletion default.
	DefaultDeleteMergedBranch = true
	// BytesPerMB is the canonical MiB byte conversion (1024^2).
	BytesPerMB int64 = 1 << 20
	// BytesPerGB is the canonical GiB byte conversion (1024^3).
	BytesPerGB int64 = 1 << 30
	// SaveLockTimeout bounds how long a save waits for saveMu plus the settings lock.
	SaveLockTimeout = 5 * time.Second
	// SaveCommitTimeout bounds commit, memory update, and audit after a commit starts.
	SaveCommitTimeout = 30 * time.Second
	// Task schedule built-in values.
	DefaultTaskBackupAt     = "02:30"
	DefaultTaskCheckFilesAt = "03:00"
	DefaultTaskClearNotifAt = "04:00"
	DefaultTaskBackupKeep   = 7
	MinTaskKeep             = 1
	MaxTaskKeep             = 30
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

func intPointer(value int) *int {
	return &value
}

func boolPointer(value bool) *bool {
	return &value
}

func boolValueDefault(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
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
	if node.Tag != "!!int" {
		return Limit{}, errors.New("limit must be an integer or none")
	}
	var value int64
	if err := node.Decode(&value); err != nil {
		return Limit{}, err
	}
	return Limit{Set: true, Value: &value}, nil
}

func parseOptionalYAMLInt(node *yaml.Node) (*int, error) {
	if node == nil || node.Kind == 0 {
		return nil, nil
	}
	if node.Kind != yaml.ScalarNode || node.Tag != "!!int" {
		return nil, errors.New("must be a whole number")
	}
	var value int64
	if err := node.Decode(&value); err != nil || value < int64(^uint(0)>>1)*-1-1 || value > int64(^uint(0)>>1) {
		return nil, errors.New("must be a whole number")
	}
	converted := int(value)
	return &converted, nil
}

func parseOptionalYAMLBool(node *yaml.Node) (*bool, error) {
	if node == nil || node.Kind == 0 {
		return nil, nil
	}
	if node.Kind != yaml.ScalarNode || node.Tag != "!!bool" {
		return nil, errors.New("must be a boolean")
	}
	var value bool
	if err := node.Decode(&value); err != nil {
		return nil, err
	}
	return &value, nil
}

func parseOptionalYAMLString(node *yaml.Node) (string, bool, error) {
	if node == nil || node.Kind == 0 {
		return "", false, nil
	}
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return "", false, errors.New("must be a string")
	}
	return node.Value, true, nil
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
	Visibility      model.Visibility
	AskAgain        *bool
}

// UserDefaults holds new-user creation defaults.
type UserDefaults struct {
	Role                    model.Role
	MaxProjects             Limit
	MinPasswordLength       *int
	SessionHours            *int
	ChangeTemporaryPassword *bool
}

// RepositoryDefaults holds new-repository defaults.
type RepositoryDefaults struct {
	Visibility         string
	MainBranch         string
	MaxFileMB          Limit
	DeleteMergedBranch *bool
}

// Defaults holds server-wide defaults.
type Defaults struct {
	Project    ProjectDefaults
	User       UserDefaults
	Repository RepositoryDefaults
}

// TaskSchedule describes one mutable scheduled task.
type TaskSchedule struct {
	Every string
	At    string
	Keep  int
}

// Tasks holds the mutable task schedules.
type Tasks struct {
	Backup             TaskSchedule
	CheckFiles         TaskSchedule
	ClearNotifications TaskSchedule
}

// Settings is the complete validated server-wide settings model.
type Settings struct {
	Company  *Company
	Defaults Defaults
	Tasks    Tasks
}

// BuiltinSettings returns the built-in settings used before any save and when
// server.yaml cannot be read.
func BuiltinSettings() Settings {
	return Settings{Defaults: Defaults{
		Project: ProjectDefaults{
			Approvals:       DefaultApprovals,
			StorageLimitGB:  Limit{Set: true, Value: int64Pointer(DefaultStorageLimitGB)},
			MaxRepositories: Limit{Set: true, Value: int64Pointer(DefaultMaxRepositories)},
			Visibility:      DefaultVisibility,
			AskAgain:        boolPointer(DefaultAskAgain),
		},
		User: UserDefaults{
			Role:                    DefaultUserRole,
			MaxProjects:             Limit{Set: true, Value: int64Pointer(DefaultMaxProjects)},
			MinPasswordLength:       intPointer(DefaultMinPasswordLength),
			SessionHours:            intPointer(DefaultSessionHours),
			ChangeTemporaryPassword: boolPointer(DefaultChangeTemporaryPassword),
		},
		Repository: RepositoryDefaults{
			Visibility:         DefaultRepositoryVisibility,
			MainBranch:         DefaultMainBranch,
			MaxFileMB:          Limit{Set: true, Value: int64Pointer(DefaultMaxFileMB)},
			DeleteMergedBranch: boolPointer(DefaultDeleteMergedBranch),
		},
	}, Tasks: builtinTasks()}
}

func builtinTasks() Tasks {
	return Tasks{
		Backup:             TaskSchedule{Every: "never", At: DefaultTaskBackupAt, Keep: DefaultTaskBackupKeep},
		CheckFiles:         TaskSchedule{Every: "never", At: DefaultTaskCheckFilesAt},
		ClearNotifications: TaskSchedule{Every: "never", At: DefaultTaskClearNotifAt},
	}
}

// Snapshot is the in-memory settings state including the current logo.
type Snapshot struct {
	Revision        *string
	Settings        Settings
	Logo            []byte
	LogoFilename    string
	LogoContentType string
}

// HasLogo reports whether a valid logo is loaded.
func (s Snapshot) HasLogo() bool {
	return len(s.Logo) > 0 && s.LogoFilename != ""
}

// Text renders the settings file exactly as it would be saved now.
func (s Snapshot) Text() (string, error) {
	logoFilename := ""
	if s.HasLogo() {
		logoFilename = s.LogoFilename
	}
	content, err := serializeServerYAML(s.Settings, logoFilename)
	if err != nil {
		return "", err
	}
	return string(content), nil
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

	mu           sync.RWMutex
	snapshot     Snapshot
	needsRewrite bool

	saveCh      chan struct{}
	lockTimeout time.Duration

	// beforeCommitHook is a test-only seam; production leaves it nil.
	beforeCommitHook func()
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
		dataDir:     dataDir,
		logger:      logger,
		snapshot:    Snapshot{Settings: BuiltinSettings()},
		saveCh:      make(chan struct{}, 1),
		lockTimeout: SaveLockTimeout,
	}
	manager.saveCh <- struct{}{}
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
		manager.needsRewrite = true
		return manager
	}
	settings, logoFilename, err := parseServerYAML(content)
	if err != nil {
		logger.Error("server.yaml is invalid; using built-in values", "error", err)
		manager.needsRewrite = true
		return manager
	}
	revision := head
	snapshot := Snapshot{Settings: settings, Revision: &revision}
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
	if m.snapshot.Revision != nil {
		revision := *m.snapshot.Revision
		copied.Revision = &revision
	}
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
	if settings.Defaults.Project.AskAgain != nil {
		cloned.Defaults.Project.AskAgain = boolPointer(*settings.Defaults.Project.AskAgain)
	}
	cloned.Defaults.User.MaxProjects = cloneLimit(settings.Defaults.User.MaxProjects)
	if settings.Defaults.User.MinPasswordLength != nil {
		cloned.Defaults.User.MinPasswordLength = intPointer(*settings.Defaults.User.MinPasswordLength)
	}
	if settings.Defaults.User.SessionHours != nil {
		cloned.Defaults.User.SessionHours = intPointer(*settings.Defaults.User.SessionHours)
	}
	if settings.Defaults.User.ChangeTemporaryPassword != nil {
		cloned.Defaults.User.ChangeTemporaryPassword = boolPointer(*settings.Defaults.User.ChangeTemporaryPassword)
	}
	cloned.Defaults.Repository.MaxFileMB = cloneLimit(settings.Defaults.Repository.MaxFileMB)
	if settings.Defaults.Repository.DeleteMergedBranch != nil {
		cloned.Defaults.Repository.DeleteMergedBranch = boolPointer(*settings.Defaults.Repository.DeleteMergedBranch)
	}
	cloned.Tasks = settings.Tasks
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
	visibility := settings.Defaults.Project.Visibility
	if visibility == "" {
		visibility = DefaultVisibility
	}
	if visibility != model.VisibilityPrivate && visibility != model.VisibilityInternal {
		return Settings{}, validationError("defaults.project.visibility", "defaults.project.visibility must be private or internal")
	}
	normalized.Defaults.Project.Visibility = visibility
	askAgain := DefaultAskAgain
	if settings.Defaults.Project.AskAgain != nil {
		askAgain = *settings.Defaults.Project.AskAgain
	}
	normalized.Defaults.Project.AskAgain = boolPointer(askAgain)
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
	minPasswordLength := DefaultMinPasswordLength
	if settings.Defaults.User.MinPasswordLength != nil {
		minPasswordLength = *settings.Defaults.User.MinPasswordLength
	}
	if minPasswordLength < 8 || minPasswordLength > 64 {
		return Settings{}, validationError("defaults.user.min_password_length", "defaults.user.min_password_length must be between 8 and 64")
	}
	normalized.Defaults.User.MinPasswordLength = intPointer(minPasswordLength)
	sessionHours := DefaultSessionHours
	if settings.Defaults.User.SessionHours != nil {
		sessionHours = *settings.Defaults.User.SessionHours
	}
	if sessionHours != 12 && sessionHours != 168 && sessionHours != 720 {
		return Settings{}, validationError("defaults.user.session_hours", "defaults.user.session_hours must be 12, 168, or 720")
	}
	normalized.Defaults.User.SessionHours = intPointer(sessionHours)
	changeTemporary := DefaultChangeTemporaryPassword
	if settings.Defaults.User.ChangeTemporaryPassword != nil {
		changeTemporary = *settings.Defaults.User.ChangeTemporaryPassword
	}
	normalized.Defaults.User.ChangeTemporaryPassword = boolPointer(changeTemporary)
	repoVisibility := settings.Defaults.Repository.Visibility
	if repoVisibility == "" {
		repoVisibility = DefaultRepositoryVisibility
	}
	if repoVisibility != "project" && repoVisibility != "private" {
		return Settings{}, validationError("defaults.repository.visibility", "defaults.repository.visibility must be project or private")
	}
	normalized.Defaults.Repository.Visibility = repoVisibility
	mainBranch := settings.Defaults.Repository.MainBranch
	if mainBranch == "" {
		mainBranch = DefaultMainBranch
	}
	if err := model.ValidateBranchName(mainBranch); err != nil {
		return Settings{}, validationError("defaults.repository.main_branch", "defaults.repository.main_branch must be a valid branch name")
	}
	normalized.Defaults.Repository.MainBranch = mainBranch
	maxFileMB, err := validateLimit(
		"defaults.repository.max_file_mb", settings.Defaults.Repository.MaxFileMB, DefaultMaxFileMB,
	)
	if err != nil {
		return Settings{}, err
	}
	if maxFileMB.Value != nil && *maxFileMB.Value > math.MaxInt64/BytesPerMB {
		return Settings{}, validationError("defaults.repository.max_file_mb", "defaults.repository.max_file_mb is too large")
	}
	normalized.Defaults.Repository.MaxFileMB = maxFileMB
	deleteMerged := DefaultDeleteMergedBranch
	if settings.Defaults.Repository.DeleteMergedBranch != nil {
		deleteMerged = *settings.Defaults.Repository.DeleteMergedBranch
	}
	normalized.Defaults.Repository.DeleteMergedBranch = boolPointer(deleteMerged)
	tasksValue, err := ValidateTasks(settings.Tasks)
	if err != nil {
		return Settings{}, err
	}
	normalized.Tasks = tasksValue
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

// ValidateTasks validates and normalizes the mutable task schedules.
func ValidateTasks(tasks Tasks) (Tasks, error) {
	normalize := func(field, every, at string, keepDefault int, withKeep bool) (TaskSchedule, error) {
		every = strings.TrimSpace(every)
		if every == "" {
			every = "never"
		}
		if every != "never" && every != "day" && every != "sunday" {
			return TaskSchedule{}, validationError(field+".every", field+".every must be never, day, or sunday")
		}
		at = strings.TrimSpace(at)
		if at == "" {
			at = "00:00"
		}
		if !validTaskAt(at) {
			return TaskSchedule{}, validationError(field+".at", field+".at must be HH:MM")
		}
		keep := 0
		if withKeep {
			keep = keepDefault
			if keep < MinTaskKeep || keep > MaxTaskKeep {
				return TaskSchedule{}, validationError(field+".keep", field+".keep must be between 1 and 30")
			}
		}
		return TaskSchedule{Every: every, At: at, Keep: keep}, nil
	}
	backupKeep := tasks.Backup.Keep
	if backupKeep == 0 {
		backupKeep = DefaultTaskBackupKeep
	}
	backup, err := normalize("tasks.backup", tasks.Backup.Every, tasks.Backup.At, backupKeep, true)
	if err != nil {
		return Tasks{}, err
	}
	if strings.TrimSpace(tasks.Backup.At) == "" {
		backup.At = DefaultTaskBackupAt
	}
	if backup.Keep < MinTaskKeep || backup.Keep > MaxTaskKeep {
		return Tasks{}, validationError("tasks.backup.keep", "tasks.backup.keep must be between 1 and 30")
	}
	checkAt := strings.TrimSpace(tasks.CheckFiles.At)
	if checkAt == "" {
		checkAt = DefaultTaskCheckFilesAt
	}
	checkFiles, err := normalize("tasks.check_files", tasks.CheckFiles.Every, checkAt, 0, false)
	if err != nil {
		return Tasks{}, err
	}
	clearAt := strings.TrimSpace(tasks.ClearNotifications.At)
	if clearAt == "" {
		clearAt = DefaultTaskClearNotifAt
	}
	clearNotifications, err := normalize("tasks.clear_notifications", tasks.ClearNotifications.Every, clearAt, 0, false)
	if err != nil {
		return Tasks{}, err
	}
	return Tasks{Backup: backup, CheckFiles: checkFiles, ClearNotifications: clearNotifications}, nil
}

// ParseTaskAt parses HH:MM using ASCII digits only (no sign or whitespace).
func ParseTaskAt(value string) (int, int, bool) {
	if len(value) != 5 || value[2] != ':' {
		return 0, 0, false
	}
	for _, index := range []int{0, 1, 3, 4} {
		if value[index] < '0' || value[index] > '9' {
			return 0, 0, false
		}
	}
	hour := int(value[0]-'0')*10 + int(value[1]-'0')
	minute := int(value[3]-'0')*10 + int(value[4]-'0')
	if hour > 23 || minute > 59 {
		return 0, 0, false
	}
	return hour, minute, true
}

func validTaskAt(value string) bool {
	_, _, ok := ParseTaskAt(value)
	return ok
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
	var logoData *logoInfo
	if len(logo) > 0 {
		validated, validateErr := validateLogo(logo)
		if validateErr != nil {
			return validationError("company.logo", LogoValidationMessage)
		}
		logoData = &validated
	}
	_, err = m.write(ctx, writeParams{
		actor: actor, settings: &normalized, logoMode: logoReplace, logo: logoData,
	})
	return err
}

type yamlFile struct {
	Version  int          `yaml:"version"`
	Company  *yamlCompany `yaml:"company,omitempty"`
	Defaults yamlDefaults `yaml:"defaults"`
	Tasks    yamlTasks    `yaml:"tasks"`
}

type yamlTasks struct {
	Backup             yamlTaskKeep   `yaml:"backup"`
	CheckFiles         yamlTaskNoKeep `yaml:"check_files"`
	ClearNotifications yamlTaskNoKeep `yaml:"clear_notifications"`
}

type yamlTaskKeep struct {
	Every string `yaml:"every"`
	At    string `yaml:"at"`
	Keep  int    `yaml:"keep"`
}

type yamlTaskNoKeep struct {
	Every string `yaml:"every"`
	At    string `yaml:"at"`
}

type yamlCompany struct {
	Name     string `yaml:"name"`
	Logo     string `yaml:"logo,omitempty"`
	TimeZone string `yaml:"time_zone"`
}

type yamlDefaults struct {
	Project    yamlProject    `yaml:"project"`
	User       yamlUser       `yaml:"user"`
	Repository yamlRepository `yaml:"repository"`
}

type yamlRepository struct {
	Visibility         string `yaml:"visibility"`
	MainBranch         string `yaml:"main_branch"`
	MaxFileMB          any    `yaml:"max_file_mb"`
	DeleteMergedBranch bool   `yaml:"delete_merged_branch"`
}

type yamlProject struct {
	Approvals       int              `yaml:"approvals"`
	StorageLimitGB  any              `yaml:"storage_limit_gb"`
	MaxRepositories any              `yaml:"max_repositories"`
	Visibility      model.Visibility `yaml:"visibility"`
	AskAgain        bool             `yaml:"ask_again"`
}

type yamlUser struct {
	Role                    model.Role `yaml:"role"`
	MaxProjects             any        `yaml:"max_projects"`
	MinPasswordLength       int        `yaml:"min_password_length"`
	SessionHours            int        `yaml:"session_hours"`
	ChangeTemporaryPassword bool       `yaml:"change_temporary_password"`
}

func limitYAMLValue(limit Limit) any {
	if limit.Value == nil {
		return "none"
	}
	return *limit.Value
}

func intValue(value *int, fallback int) int {
	if value == nil {
		return fallback
	}
	return *value
}

func serializeServerYAML(settings Settings, logoFilename string) ([]byte, error) {
	file := yamlFile{
		Version: CurrentVersion,
		Defaults: yamlDefaults{
			Project: yamlProject{
				Approvals:       settings.Defaults.Project.Approvals,
				StorageLimitGB:  limitYAMLValue(settings.Defaults.Project.StorageLimitGB),
				MaxRepositories: limitYAMLValue(settings.Defaults.Project.MaxRepositories),
				Visibility:      settings.Defaults.Project.Visibility,
				AskAgain:        settings.Defaults.Project.AskAgain != nil && *settings.Defaults.Project.AskAgain,
			},
			User: yamlUser{
				Role:                    settings.Defaults.User.Role,
				MaxProjects:             limitYAMLValue(settings.Defaults.User.MaxProjects),
				MinPasswordLength:       intValue(settings.Defaults.User.MinPasswordLength, DefaultMinPasswordLength),
				SessionHours:            intValue(settings.Defaults.User.SessionHours, DefaultSessionHours),
				ChangeTemporaryPassword: boolValueDefault(settings.Defaults.User.ChangeTemporaryPassword, DefaultChangeTemporaryPassword),
			},
			Repository: yamlRepository{
				Visibility:         settings.Defaults.Repository.Visibility,
				MainBranch:         settings.Defaults.Repository.MainBranch,
				MaxFileMB:          limitYAMLValue(settings.Defaults.Repository.MaxFileMB),
				DeleteMergedBranch: settings.Defaults.Repository.DeleteMergedBranch != nil && *settings.Defaults.Repository.DeleteMergedBranch,
			},
		},
		Tasks: yamlTasks{
			Backup:             yamlTaskKeep{Every: settings.Tasks.Backup.Every, At: settings.Tasks.Backup.At, Keep: settings.Tasks.Backup.Keep},
			CheckFiles:         yamlTaskNoKeep{Every: settings.Tasks.CheckFiles.Every, At: settings.Tasks.CheckFiles.At},
			ClearNotifications: yamlTaskNoKeep{Every: settings.Tasks.ClearNotifications.Every, At: settings.Tasks.ClearNotifications.At},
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
		Version yaml.Node `yaml:"version"`
		Company *struct {
			Name     *string `yaml:"name"`
			Logo     *string `yaml:"logo"`
			TimeZone *string `yaml:"time_zone"`
		} `yaml:"company"`
		Tasks *struct {
			Backup *struct {
				Every yaml.Node `yaml:"every"`
				At    yaml.Node `yaml:"at"`
				Keep  yaml.Node `yaml:"keep"`
			} `yaml:"backup"`
			CheckFiles *struct {
				Every yaml.Node `yaml:"every"`
				At    yaml.Node `yaml:"at"`
			} `yaml:"check_files"`
			ClearNotifications *struct {
				Every yaml.Node `yaml:"every"`
				At    yaml.Node `yaml:"at"`
			} `yaml:"clear_notifications"`
		} `yaml:"tasks"`
		Defaults *struct {
			Project *struct {
				Approvals       yaml.Node `yaml:"approvals"`
				StorageLimitGB  yaml.Node `yaml:"storage_limit_gb"`
				MaxRepositories yaml.Node `yaml:"max_repositories"`
				Visibility      yaml.Node `yaml:"visibility"`
				AskAgain        yaml.Node `yaml:"ask_again"`
			} `yaml:"project"`
			User *struct {
				Role                    yaml.Node `yaml:"role"`
				MaxProjects             yaml.Node `yaml:"max_projects"`
				MinPasswordLength       yaml.Node `yaml:"min_password_length"`
				SessionHours            yaml.Node `yaml:"session_hours"`
				ChangeTemporaryPassword yaml.Node `yaml:"change_temporary_password"`
			} `yaml:"user"`
			Repository *struct {
				Visibility         yaml.Node `yaml:"visibility"`
				MainBranch         yaml.Node `yaml:"main_branch"`
				MaxFileMB          yaml.Node `yaml:"max_file_mb"`
				DeleteMergedBranch yaml.Node `yaml:"delete_merged_branch"`
			} `yaml:"repository"`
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
	version, versionErr := parseOptionalYAMLInt(&raw.Version)
	if versionErr != nil || version == nil || *version != CurrentVersion {
		return Settings{}, "", errors.New("version must be 1")
	}
	if raw.Defaults == nil || raw.Defaults.Project == nil || raw.Defaults.Project.Approvals.Kind == 0 {
		return Settings{}, "", errors.New("defaults.project.approvals is required")
	}
	approvalsValue, approvalsErr := parseOptionalYAMLInt(&raw.Defaults.Project.Approvals)
	if approvalsErr != nil || approvalsValue == nil {
		return Settings{}, "", errors.New("defaults.project.approvals must be a whole number between 0 and 3")
	}
	storageLimit, err := parseYAMLLimit(&raw.Defaults.Project.StorageLimitGB)
	if err != nil {
		return Settings{}, "", errors.New("defaults.project.storage_limit_gb must be 1 or more, or none")
	}
	maxRepositories, err := parseYAMLLimit(&raw.Defaults.Project.MaxRepositories)
	if err != nil {
		return Settings{}, "", errors.New("defaults.project.max_repositories must be 1 or more, or none")
	}
	visibility := DefaultVisibility
	if value, present, visibilityErr := parseOptionalYAMLString(&raw.Defaults.Project.Visibility); visibilityErr != nil || (present && value == "") {
		return Settings{}, "", errors.New("defaults.project.visibility must be private or internal")
	} else if present {
		visibility = model.Visibility(value)
	}
	askAgain, askErr := parseOptionalYAMLBool(&raw.Defaults.Project.AskAgain)
	if askErr != nil {
		return Settings{}, "", errors.New("defaults.project.ask_again must be true or false")
	}
	settings := Settings{Defaults: Defaults{
		Project: ProjectDefaults{
			Approvals:       *approvalsValue,
			StorageLimitGB:  storageLimit,
			MaxRepositories: maxRepositories,
			Visibility:      visibility,
			AskAgain:        askAgain,
		},
	}}
	if settings.Defaults.Project.Approvals < 0 || settings.Defaults.Project.Approvals > 3 {
		return Settings{}, "", errors.New("defaults.project.approvals must be between 0 and 3")
	}
	if raw.Defaults.User != nil {
		if roleValue, present, roleErr := parseOptionalYAMLString(&raw.Defaults.User.Role); roleErr != nil || (present && roleValue == "") {
			return Settings{}, "", errors.New("defaults.user.role must be member or manager")
		} else if present {
			settings.Defaults.User.Role = model.Role(roleValue)
		}
		maxProjects, limitErr := parseYAMLLimit(&raw.Defaults.User.MaxProjects)
		if limitErr != nil {
			return Settings{}, "", errors.New("defaults.user.max_projects must be 1 or more, or none")
		}
		settings.Defaults.User.MaxProjects = maxProjects
		minPassword, minErr := parseOptionalYAMLInt(&raw.Defaults.User.MinPasswordLength)
		if minErr != nil {
			return Settings{}, "", errors.New("defaults.user.min_password_length must be a whole number between 8 and 64")
		}
		settings.Defaults.User.MinPasswordLength = minPassword
		sessionHours, sessionErr := parseOptionalYAMLInt(&raw.Defaults.User.SessionHours)
		if sessionErr != nil {
			return Settings{}, "", errors.New("defaults.user.session_hours must be a whole number (12, 168, or 720)")
		}
		settings.Defaults.User.SessionHours = sessionHours
		changeTemporary, changeErr := parseOptionalYAMLBool(&raw.Defaults.User.ChangeTemporaryPassword)
		if changeErr != nil {
			return Settings{}, "", errors.New("defaults.user.change_temporary_password must be true or false")
		}
		settings.Defaults.User.ChangeTemporaryPassword = changeTemporary
	}
	if raw.Defaults.Repository != nil {
		if value, present, repoErr := parseOptionalYAMLString(&raw.Defaults.Repository.Visibility); repoErr != nil || (present && value == "") {
			return Settings{}, "", errors.New("defaults.repository.visibility must be project or private")
		} else if present {
			settings.Defaults.Repository.Visibility = value
		}
		if value, present, repoErr := parseOptionalYAMLString(&raw.Defaults.Repository.MainBranch); repoErr != nil || (present && value == "") {
			return Settings{}, "", errors.New("defaults.repository.main_branch must be a valid branch name")
		} else if present {
			settings.Defaults.Repository.MainBranch = value
		}
		maxFileMB, limitErr := parseYAMLLimit(&raw.Defaults.Repository.MaxFileMB)
		if limitErr != nil {
			return Settings{}, "", errors.New("defaults.repository.max_file_mb must be 1 or more, or none")
		}
		settings.Defaults.Repository.MaxFileMB = maxFileMB
		deleteMerged, deleteErr := parseOptionalYAMLBool(&raw.Defaults.Repository.DeleteMergedBranch)
		if deleteErr != nil {
			return Settings{}, "", errors.New("defaults.repository.delete_merged_branch must be true or false")
		}
		settings.Defaults.Repository.DeleteMergedBranch = deleteMerged
	}
	tasksValue := builtinTasks()
	parseTaskSchedule := func(nodeEvery, nodeAt *yaml.Node, field string) (string, string, error) {
		every := "never"
		if nodeEvery != nil && nodeEvery.Kind != 0 {
			value, present, err := parseOptionalYAMLString(nodeEvery)
			if err != nil || (present && value == "") {
				return "", "", errors.New(field + ".every must be never, day, or sunday")
			}
			if present {
				every = value
			}
		}
		at := ""
		if nodeAt != nil && nodeAt.Kind != 0 {
			value, present, err := parseOptionalYAMLString(nodeAt)
			if err != nil || (present && value == "") {
				return "", "", errors.New(field + ".at must be HH:MM")
			}
			if present {
				at = value
			}
		}
		return every, at, nil
	}
	if raw.Tasks != nil {
		if raw.Tasks.Backup != nil {
			every, at, err := parseTaskSchedule(&raw.Tasks.Backup.Every, &raw.Tasks.Backup.At, "tasks.backup")
			if err != nil {
				return Settings{}, "", err
			}
			keep := DefaultTaskBackupKeep
			if raw.Tasks.Backup.Keep.Kind != 0 {
				parsed, err := parseOptionalYAMLInt(&raw.Tasks.Backup.Keep)
				if err != nil || parsed == nil || *parsed < MinTaskKeep || *parsed > MaxTaskKeep {
					return Settings{}, "", errors.New("tasks.backup.keep must be a whole number between 1 and 30")
				}
				keep = *parsed
			}
			tasksValue.Backup = TaskSchedule{Every: every, At: at, Keep: keep}
		}
		if raw.Tasks.CheckFiles != nil {
			every, at, err := parseTaskSchedule(&raw.Tasks.CheckFiles.Every, &raw.Tasks.CheckFiles.At, "tasks.check_files")
			if err != nil {
				return Settings{}, "", err
			}
			if at == "" {
				at = DefaultTaskCheckFilesAt
			}
			tasksValue.CheckFiles = TaskSchedule{Every: every, At: at}
		}
		if raw.Tasks.ClearNotifications != nil {
			every, at, err := parseTaskSchedule(&raw.Tasks.ClearNotifications.Every, &raw.Tasks.ClearNotifications.At, "tasks.clear_notifications")
			if err != nil {
				return Settings{}, "", err
			}
			if at == "" {
				at = DefaultTaskClearNotifAt
			}
			tasksValue.ClearNotifications = TaskSchedule{Every: every, At: at}
		}
	}
	if tasksValue.Backup.At == "" {
		tasksValue.Backup.At = DefaultTaskBackupAt
	}
	settings.Tasks = tasksValue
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
