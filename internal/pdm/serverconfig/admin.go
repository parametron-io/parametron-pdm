package serverconfig

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"reflect"
	"strings"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
)

// KeyChange describes one changed settings key with its old and new value.
type KeyChange struct {
	Old any `json:"old"`
	New any `json:"new"`
}

// UpdateResult reports one settings or logo update result.
type UpdateResult struct {
	Snapshot Snapshot
	Changed  bool
	Changes  map[string]KeyChange
}

type logoMode int

const (
	logoPreserve logoMode = iota
	logoReplace
	logoDelete
)

type writeParams struct {
	actor            model.User
	settings         *Settings
	tasks            *Tasks
	preserveTasks    bool
	taskUpdate       func(*Tasks) error
	logoMode         logoMode
	logo             *logoInfo
	checkRevision    bool
	expectedRevision *string
	skipIfSame       bool
}

func (m *Manager) UpdateSettings(ctx context.Context, actor model.User, expectedRevision *string, settings Settings) (UpdateResult, error) {
	normalized, err := ValidateSettings(settings)
	if err != nil {
		return UpdateResult{}, err
	}
	return m.write(ctx, writeParams{
		actor: actor, settings: &normalized, preserveTasks: true, logoMode: logoPreserve,
		checkRevision: true, expectedRevision: expectedRevision, skipIfSame: true,
	})
}

// UpdateTasks validates and saves the task schedule section while preserving
// all other server settings and the logo.
func (m *Manager) UpdateTasks(ctx context.Context, actor model.User, tasks Tasks) (UpdateResult, error) {
	normalized, err := ValidateTasks(tasks)
	if err != nil {
		return UpdateResult{}, err
	}
	return m.write(ctx, writeParams{
		actor: actor, tasks: &normalized, logoMode: logoPreserve, skipIfSame: true,
	})
}

// UpdateTaskSchedule reads the current tasks inside the settings lock, changes
// only taskID, validates the merged tasks, and writes one commit.
func (m *Manager) UpdateTaskSchedule(ctx context.Context, actor model.User, taskID string, schedule TaskSchedule) (UpdateResult, error) {
	return m.write(ctx, writeParams{
		actor: actor, logoMode: logoPreserve, skipIfSame: true,
		taskUpdate: func(tasks *Tasks) error {
			switch taskID {
			case model.TaskBackup:
				tasks.Backup = schedule
			case model.TaskCheckFiles:
				tasks.CheckFiles = schedule
			case model.TaskClearNotifications:
				tasks.ClearNotifications = schedule
			default:
				return validationError("tasks."+taskID, "task schedule cannot be changed")
			}
			return nil
		},
	})
}

func (m *Manager) UpdateLogo(ctx context.Context, actor model.User, expectedRevision *string, logo []byte) (UpdateResult, error) {
	logoData, err := validateLogo(logo)
	if err != nil {
		return UpdateResult{}, validationError("company.logo", LogoValidationMessage)
	}
	return m.write(ctx, writeParams{
		actor: actor, logoMode: logoReplace, logo: &logoData,
		checkRevision: true, expectedRevision: expectedRevision, skipIfSame: true,
	})
}

func (m *Manager) DeleteLogo(ctx context.Context, actor model.User, expectedRevision *string) (UpdateResult, error) {
	return m.write(ctx, writeParams{
		actor: actor, logoMode: logoDelete,
		checkRevision: true, expectedRevision: expectedRevision, skipIfSame: true,
	})
}

func (m *Manager) write(ctx context.Context, params writeParams) (UpdateResult, error) {
	authorName := strings.TrimSpace(params.actor.Username)
	authorEmail := strings.TrimSpace(params.actor.Email)
	if authorName == "" || authorEmail == "" {
		return UpdateResult{}, model.NewError("invalid_request", "author username and email are required")
	}

	if strings.TrimSpace(m.dataDir) == "" {
		return UpdateResult{}, model.NewError("storage_failed", "server settings data directory is required")
	}
	if err := os.MkdirAll(m.dataDir, 0o755); err != nil {
		return UpdateResult{}, model.NewError("storage_failed", "create server settings data directory failed")
	}
	lockTimeout := m.lockTimeout
	if lockTimeout <= 0 {
		lockTimeout = SaveLockTimeout
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, lockTimeout)
	if err := m.acquireSaveSlot(waitCtx); err != nil {
		cancelWait()
		if errors.Is(err, context.DeadlineExceeded) {
			return UpdateResult{}, model.NewError("settings_busy", "server settings are busy; try again")
		}
		return UpdateResult{}, model.NewError("storage_failed", "lock server settings failed")
	}
	defer m.releaseSaveSlot()
	release, err := AcquireLock(waitCtx, m.dataDir)
	cancelWait()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return UpdateResult{}, model.NewError("settings_busy", "server settings are busy; try again")
		}
		return UpdateResult{}, model.NewError("storage_failed", "lock server settings failed")
	}
	defer release()

	current := m.Snapshot()
	if params.checkRevision && !revisionsEqual(current.Revision, params.expectedRevision) {
		return UpdateResult{}, model.NewError("settings_changed", "server settings were changed by another save")
	}
	normalized := cloneSettings(current.Settings)
	if params.settings != nil {
		normalized = cloneSettings(*params.settings)
	}
	if params.preserveTasks {
		normalized.Tasks = current.Settings.Tasks
	}
	if params.tasks != nil {
		tasksValue, validateErr := ValidateTasks(*params.tasks)
		if validateErr != nil {
			return UpdateResult{}, validateErr
		}
		normalized.Tasks = tasksValue
	}
	if params.taskUpdate != nil {
		tasksValue := normalized.Tasks
		if err := params.taskUpdate(&tasksValue); err != nil {
			return UpdateResult{}, err
		}
		validated, err := ValidateTasks(tasksValue)
		if err != nil {
			return UpdateResult{}, err
		}
		normalized.Tasks = validated
	}
	var desiredLogo *logoInfo
	switch params.logoMode {
	case logoPreserve:
		desiredLogo = snapshotLogoInfo(current)
	case logoReplace:
		if params.logo != nil {
			copied := *params.logo
			copied.bytes = append([]byte(nil), params.logo.bytes...)
			desiredLogo = &copied
		}
	case logoDelete:
		desiredLogo = nil
	}
	if desiredLogo != nil && normalized.Company == nil {
		return UpdateResult{}, validationError("company.logo", "logo requires company settings")
	}
	currentLogo := snapshotLogoInfo(current)
	changes := diffSettingsAndLogo(current.Settings, normalized, currentLogo, desiredLogo)
	m.mu.RLock()
	needsRewrite := m.needsRewrite
	m.mu.RUnlock()
	if params.skipIfSame && !needsRewrite && settingsEqual(current.Settings, normalized) && logoInfosEqual(currentLogo, desiredLogo) {
		return UpdateResult{Snapshot: current, Changed: false, Changes: map[string]KeyChange{}}, nil
	}

	commitCtx, cancelCommit := context.WithTimeout(context.WithoutCancel(ctx), SaveCommitTimeout)
	defer cancelCommit()
	if m.beforeCommitHook != nil {
		m.beforeCommitHook()
	}

	repoDir := RepoPath(m.dataDir)
	createFresh := false
	if info, statErr := os.Stat(repoDir); statErr != nil {
		if !os.IsNotExist(statErr) {
			return UpdateResult{}, model.NewError("storage_failed", "inspect server settings repository failed")
		}
		createFresh = true
	} else if !info.IsDir() {
		return UpdateResult{}, model.NewError("storage_failed", "server settings repository path is not a directory")
	} else {
		entries, readErr := os.ReadDir(repoDir)
		if readErr != nil {
			return UpdateResult{}, model.NewError("storage_failed", "inspect server settings repository failed")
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
			return UpdateResult{}, model.NewError("storage_failed", "create temporary server settings repository path failed")
		}
		if _, err := gitstore.InitBareAt(commitCtx, tempPath, "main"); err != nil {
			return UpdateResult{}, model.NewError("storage_failed", "initialize server settings repository failed")
		}
		tempRepoDir = tempPath
		workDir = tempPath
		defer func() {
			if tempRepoDir != "" {
				_ = os.RemoveAll(tempRepoDir)
			}
		}()
	}
	parent, exists, err := gitstore.Head(commitCtx, workDir, "main")
	if err != nil {
		return UpdateResult{}, model.NewError("storage_failed", "read server settings repository failed")
	}
	if !exists {
		parent = ""
	}
	logoFilename := ""
	if desiredLogo != nil {
		logoFilename = desiredLogo.filename
	}
	content, err := serializeServerYAML(normalized, logoFilename)
	if err != nil {
		return UpdateResult{}, model.NewError("storage_failed", "serialize server settings failed")
	}
	commitChanges := make([]gitstore.CommitChange, 0, 4)
	settingsSum := sha256.Sum256(content)
	commitChanges = append(commitChanges, gitstore.CommitChange{
		Path: SettingsFile, Action: "add", Content: content, SHA256: hex.EncodeToString(settingsSum[:]),
	})
	if desiredLogo != nil {
		logoSum := sha256.Sum256(desiredLogo.bytes)
		commitChanges = append(commitChanges, gitstore.CommitChange{
			Path: desiredLogo.filename, Action: "add", Content: desiredLogo.bytes, SHA256: hex.EncodeToString(logoSum[:]),
		})
	}
	if parent != "" {
		existingPaths, err := gitstore.ListTreePaths(commitCtx, workDir, parent)
		if err != nil {
			return UpdateResult{}, model.NewError("storage_failed", "read server settings tree failed")
		}
		for _, existing := range existingPaths {
			if (existing == LogoPNGFile || existing == LogoJPEGFile) && existing != logoFilename {
				commitChanges = append(commitChanges, gitstore.CommitChange{Path: existing, Action: "delete"})
			}
		}
	}
	now := time.Now().UTC()
	commitSHA, _, err := gitstore.BuildCommit(commitCtx, gitstore.BuildCommitParams{
		RepoDir:             workDir,
		Parent:              parent,
		IdempotencyKey:      "server-settings",
		Message:             "Update server settings",
		AuthorDate:          now,
		Changes:             commitChanges,
		AuthorName:          authorName,
		AuthorEmail:         authorEmail,
		OmitIntentTrailer:   true,
		StoreBinaryVerbatim: true,
	})
	if err != nil {
		return UpdateResult{}, model.NewError("storage_failed", "construct server settings commit failed")
	}
	if err := gitstore.UpdateRefCAS(commitCtx, workDir, "main", commitSHA, parent); err != nil {
		return UpdateResult{}, model.NewError("storage_failed", "update server settings branch failed")
	}
	if createFresh {
		if _, statErr := os.Stat(repoDir); statErr == nil {
			entries, readErr := os.ReadDir(repoDir)
			if readErr != nil || len(entries) != 0 {
				return UpdateResult{}, model.NewError("storage_failed", "refusing to replace non-empty server settings path")
			}
			if err := os.Remove(repoDir); err != nil {
				return UpdateResult{}, model.NewError("storage_failed", "replace empty server settings directory failed")
			}
		} else if !os.IsNotExist(statErr) {
			return UpdateResult{}, model.NewError("storage_failed", "inspect server settings repository failed")
		}
		if err := os.Rename(tempRepoDir, repoDir); err != nil {
			return UpdateResult{}, model.NewError("storage_failed", "promote server settings repository failed")
		}
		tempRepoDir = ""
	}
	revision := commitSHA
	snapshot := Snapshot{Revision: &revision, Settings: cloneSettings(normalized)}
	if desiredLogo != nil {
		snapshot.Logo = append([]byte(nil), desiredLogo.bytes...)
		snapshot.LogoFilename = desiredLogo.filename
		snapshot.LogoContentType = desiredLogo.contentType
	}
	m.mu.Lock()
	m.snapshot = snapshot
	m.needsRewrite = false
	m.mu.Unlock()
	return UpdateResult{Snapshot: m.Snapshot(), Changed: true, Changes: changes}, nil
}

func (m *Manager) acquireSaveSlot(ctx context.Context) error {
	if m.saveCh == nil {
		return errors.New("server settings save slot is not initialized")
	}
	select {
	case <-m.saveCh:
		return nil
	default:
	}
	select {
	case <-m.saveCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) releaseSaveSlot() {
	m.saveCh <- struct{}{}
}

func snapshotLogoInfo(snapshot Snapshot) *logoInfo {
	if !snapshot.HasLogo() {
		return nil
	}
	return &logoInfo{
		filename:    snapshot.LogoFilename,
		contentType: snapshot.LogoContentType,
		bytes:       append([]byte(nil), snapshot.Logo...),
	}
}

func revisionsEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func logoInfosEqual(a, b *logoInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.filename == b.filename && a.contentType == b.contentType && bytes.Equal(a.bytes, b.bytes)
}

func limitValue(limit Limit) any {
	if limit.Value == nil {
		return nil
	}
	return *limit.Value
}

func companyValue(company *Company, pick func(*Company) string) any {
	if company == nil {
		return nil
	}
	return pick(company)
}

func boolSettingValue(value *bool, fallback bool) any {
	if value == nil {
		return fallback
	}
	return *value
}

func intSettingValue(value *int, fallback int) any {
	if value == nil {
		return fallback
	}
	return *value
}

func diffSettingsAndLogo(oldSettings, newSettings Settings, oldLogo, newLogo *logoInfo) map[string]KeyChange {
	changes := map[string]KeyChange{}
	add := func(key string, oldValue, newValue any) {
		if !reflect.DeepEqual(oldValue, newValue) {
			changes[key] = KeyChange{Old: oldValue, New: newValue}
		}
	}
	oldCompany, newCompany := oldSettings.Company, newSettings.Company
	add("company.name", companyValue(oldCompany, func(c *Company) string { return c.Name }), companyValue(newCompany, func(c *Company) string { return c.Name }))
	add("company.time_zone", companyValue(oldCompany, func(c *Company) string { return c.TimeZone }), companyValue(newCompany, func(c *Company) string { return c.TimeZone }))
	add("defaults.project.approvals", oldSettings.Defaults.Project.Approvals, newSettings.Defaults.Project.Approvals)
	add("defaults.project.storage_limit_gb", limitValue(oldSettings.Defaults.Project.StorageLimitGB), limitValue(newSettings.Defaults.Project.StorageLimitGB))
	add("defaults.project.max_repositories", limitValue(oldSettings.Defaults.Project.MaxRepositories), limitValue(newSettings.Defaults.Project.MaxRepositories))
	add("defaults.project.visibility", string(oldSettings.Defaults.Project.Visibility), string(newSettings.Defaults.Project.Visibility))
	add("defaults.project.ask_again", boolSettingValue(oldSettings.Defaults.Project.AskAgain, DefaultAskAgain), boolSettingValue(newSettings.Defaults.Project.AskAgain, DefaultAskAgain))
	add("defaults.user.role", string(oldSettings.Defaults.User.Role), string(newSettings.Defaults.User.Role))
	add("defaults.user.max_projects", limitValue(oldSettings.Defaults.User.MaxProjects), limitValue(newSettings.Defaults.User.MaxProjects))
	add("defaults.user.min_password_length", intSettingValue(oldSettings.Defaults.User.MinPasswordLength, DefaultMinPasswordLength), intSettingValue(newSettings.Defaults.User.MinPasswordLength, DefaultMinPasswordLength))
	add("defaults.user.session_hours", intSettingValue(oldSettings.Defaults.User.SessionHours, DefaultSessionHours), intSettingValue(newSettings.Defaults.User.SessionHours, DefaultSessionHours))
	add("defaults.user.change_temporary_password", boolSettingValue(oldSettings.Defaults.User.ChangeTemporaryPassword, DefaultChangeTemporaryPassword), boolSettingValue(newSettings.Defaults.User.ChangeTemporaryPassword, DefaultChangeTemporaryPassword))
	add("defaults.repository.visibility", oldSettings.Defaults.Repository.Visibility, newSettings.Defaults.Repository.Visibility)
	add("defaults.repository.main_branch", oldSettings.Defaults.Repository.MainBranch, newSettings.Defaults.Repository.MainBranch)
	add("defaults.repository.max_file_mb", limitValue(oldSettings.Defaults.Repository.MaxFileMB), limitValue(newSettings.Defaults.Repository.MaxFileMB))
	add("defaults.repository.delete_merged_branch", boolSettingValue(oldSettings.Defaults.Repository.DeleteMergedBranch, DefaultDeleteMergedBranch), boolSettingValue(newSettings.Defaults.Repository.DeleteMergedBranch, DefaultDeleteMergedBranch))
	add("tasks.backup.every", oldSettings.Tasks.Backup.Every, newSettings.Tasks.Backup.Every)
	add("tasks.backup.at", oldSettings.Tasks.Backup.At, newSettings.Tasks.Backup.At)
	add("tasks.backup.keep", oldSettings.Tasks.Backup.Keep, newSettings.Tasks.Backup.Keep)
	add("tasks.check_files.every", oldSettings.Tasks.CheckFiles.Every, newSettings.Tasks.CheckFiles.Every)
	add("tasks.check_files.at", oldSettings.Tasks.CheckFiles.At, newSettings.Tasks.CheckFiles.At)
	add("tasks.clear_notifications.every", oldSettings.Tasks.ClearNotifications.Every, newSettings.Tasks.ClearNotifications.Every)
	add("tasks.clear_notifications.at", oldSettings.Tasks.ClearNotifications.At, newSettings.Tasks.ClearNotifications.At)
	if !logoInfosEqual(oldLogo, newLogo) {
		var oldValue, newValue any
		if oldLogo != nil {
			oldValue = oldLogo.filename
		}
		if newLogo != nil {
			newValue = newLogo.filename
		}
		changes["company.logo"] = KeyChange{Old: oldValue, New: newValue}
	}
	return changes
}

func settingsEqual(a, b Settings) bool {
	if (a.Company == nil) != (b.Company == nil) {
		return false
	}
	if a.Company != nil && (a.Company.Name != b.Company.Name || a.Company.TimeZone != b.Company.TimeZone) {
		return false
	}
	if a.Defaults.Project.Approvals != b.Defaults.Project.Approvals ||
		!limitEqual(a.Defaults.Project.StorageLimitGB, b.Defaults.Project.StorageLimitGB) ||
		!limitEqual(a.Defaults.Project.MaxRepositories, b.Defaults.Project.MaxRepositories) ||
		a.Defaults.Project.Visibility != b.Defaults.Project.Visibility ||
		boolSettingValue(a.Defaults.Project.AskAgain, DefaultAskAgain) != boolSettingValue(b.Defaults.Project.AskAgain, DefaultAskAgain) ||
		a.Defaults.User.Role != b.Defaults.User.Role ||
		!limitEqual(a.Defaults.User.MaxProjects, b.Defaults.User.MaxProjects) ||
		intSettingValue(a.Defaults.User.MinPasswordLength, DefaultMinPasswordLength) != intSettingValue(b.Defaults.User.MinPasswordLength, DefaultMinPasswordLength) ||
		intSettingValue(a.Defaults.User.SessionHours, DefaultSessionHours) != intSettingValue(b.Defaults.User.SessionHours, DefaultSessionHours) ||
		boolSettingValue(a.Defaults.User.ChangeTemporaryPassword, DefaultChangeTemporaryPassword) != boolSettingValue(b.Defaults.User.ChangeTemporaryPassword, DefaultChangeTemporaryPassword) ||
		a.Defaults.Repository.Visibility != b.Defaults.Repository.Visibility ||
		a.Defaults.Repository.MainBranch != b.Defaults.Repository.MainBranch ||
		!limitEqual(a.Defaults.Repository.MaxFileMB, b.Defaults.Repository.MaxFileMB) ||
		boolSettingValue(a.Defaults.Repository.DeleteMergedBranch, DefaultDeleteMergedBranch) != boolSettingValue(b.Defaults.Repository.DeleteMergedBranch, DefaultDeleteMergedBranch) {
		return false
	}
	if a.Tasks != b.Tasks {
		return false
	}
	return true
}

func limitEqual(a, b Limit) bool {
	if (a.Value == nil) != (b.Value == nil) {
		return false
	}
	return a.Value == nil || *a.Value == *b.Value
}
