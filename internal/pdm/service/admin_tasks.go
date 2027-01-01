package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
)

const (
	taskRecoveryInterval     = time.Minute
	taskNotificationInterval = 5 * time.Second
	taskSchedulerTick        = 500 * time.Millisecond
	taskMissedCatchupDelay   = 10 * time.Minute
	taskStaleIntentAge       = 5 * time.Minute
	taskOrphanObjectGrace    = 24 * time.Hour
	taskNotificationBatch    = 100
	taskRunDBCleanupTimeout  = 10 * time.Second
)

// TaskScheduleInput is the validated mutable task schedule update input.
type TaskScheduleInput struct {
	Every string
	At    string
	Keep  *int
}

type taskManager struct {
	s *Service

	mu             sync.Mutex
	running        map[string]context.CancelFunc
	fixedLast      map[string]*model.AdminTaskRun
	backupDir      string
	storageSem     chan struct{}
	baseCtx        context.Context
	baseCancel     context.CancelFunc
	started        bool
	stopping       bool
	wg             sync.WaitGroup
	pendingCatchup map[string]time.Time
	wakeCh         chan struct{}
	nowFn          func() time.Time

	// createOnlineBackup is a test seam; production uses backup.CreateOnline.
	createOnlineBackup func(context.Context, backup.OnlineCreateOptions) (backup.CreateResult, error)
}

func newTaskManager(s *Service) *taskManager {
	return &taskManager{
		s:              s,
		running:        map[string]context.CancelFunc{},
		fixedLast:      map[string]*model.AdminTaskRun{},
		storageSem:     make(chan struct{}, 1),
		pendingCatchup: map[string]time.Time{},
		wakeCh:         make(chan struct{}, 1),
		nowFn:          time.Now,
	}
}

func (s *Service) tasks() *taskManager {
	s.taskOnce.Do(func() {
		s.taskMgr = newTaskManager(s)
	})
	return s.taskMgr
}

func (tm *taskManager) now() time.Time {
	if tm.nowFn != nil {
		if value := tm.nowFn(); !value.IsZero() {
			return value.UTC()
		}
	}
	return time.Now().UTC()
}

// ConfigureTaskBackupDir configures the parent folder for task backups.
func (s *Service) ConfigureTaskBackupDir(dir string) {
	tm := s.tasks()
	tm.mu.Lock()
	defer tm.mu.Unlock()
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		tm.backupDir = ""
		return
	}
	if abs, err := filepath.Abs(trimmed); err == nil {
		tm.backupDir = filepath.Clean(abs)
	} else {
		tm.backupDir = filepath.Clean(trimmed)
	}
}

func (tm *taskManager) configuredBackupDir() string {
	tm.mu.Lock()
	dir := tm.backupDir
	tm.mu.Unlock()
	if strings.TrimSpace(dir) == "" {
		dir = strings.TrimSpace(os.Getenv("PDM_BACKUP_DIR"))
	}
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = filepath.Clean(abs)
	}
	return dir
}

func backupDirWritable(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	if info.Mode().Perm()&0o200 == 0 {
		return false
	}
	file, err := os.CreateTemp(dir, ".parametron-backup-check-*")
	if err != nil {
		return false
	}
	name := file.Name()
	_ = file.Close()
	_ = os.Remove(name)
	return true
}

// BackupDirectoryAvailable reports whether the configured backup folder exists
// and is writable right now.
func (s *Service) BackupDirectoryAvailable() bool {
	return backupDirWritable(s.tasks().configuredBackupDir())
}

func (s *Service) currentServerSettings() serverconfig.Settings {
	if s.serverConfig == nil {
		return serverconfig.BuiltinSettings()
	}
	return s.serverConfig.Settings()
}

func (s *Service) mutableTaskSchedule(taskID string) (serverconfig.TaskSchedule, bool) {
	settings := s.currentServerSettings()
	switch taskID {
	case model.TaskBackup:
		return settings.Tasks.Backup, true
	case model.TaskCheckFiles:
		return settings.Tasks.CheckFiles, true
	case model.TaskClearNotifications:
		return settings.Tasks.ClearNotifications, true
	default:
		return serverconfig.TaskSchedule{}, false
	}
}

func taskIDValid(taskID string) bool {
	switch taskID {
	case model.TaskBackup, model.TaskRecovery, model.TaskNotifications, model.TaskCheckFiles, model.TaskClearNotifications:
		return true
	default:
		return false
	}
}

func taskFixed(taskID string) bool {
	return taskID == model.TaskRecovery || taskID == model.TaskNotifications
}

func (s *Service) taskIsRunning(taskID string) bool {
	tm := s.tasks()
	tm.mu.Lock()
	defer tm.mu.Unlock()
	_, ok := tm.running[taskID]
	return ok
}

func formatTaskTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func (s *Service) adminTaskScheduleJSON(taskID string) *model.AdminTaskSchedule {
	if taskFixed(taskID) {
		return nil
	}
	schedule, _ := s.mutableTaskSchedule(taskID)
	var keep *int
	if taskID == model.TaskBackup {
		value := schedule.Keep
		if value < serverconfig.MinTaskKeep || value > serverconfig.MaxTaskKeep {
			value = serverconfig.DefaultTaskBackupKeep
		}
		keep = &value
	}
	return &model.AdminTaskSchedule{Every: schedule.Every, At: schedule.At, Keep: keep}
}

func (s *Service) adminTaskNextRun(taskID string, now time.Time) *string {
	if taskFixed(taskID) {
		var interval time.Duration
		if taskID == model.TaskRecovery {
			interval = taskRecoveryInterval
		} else {
			interval = taskNotificationInterval
		}
		next := now.UTC().Truncate(interval).Add(interval)
		formatted := formatTaskTime(next)
		return &formatted
	}
	schedule, _ := s.mutableTaskSchedule(taskID)
	if schedule.Every == "never" || schedule.Every == "" {
		return nil
	}
	loc := TaskScheduleLocation(s.currentServerSettings())
	next, ok := NextTaskOccurrence(now.UTC(), schedule, loc)
	if !ok {
		return nil
	}
	formatted := formatTaskTime(next)
	return &formatted
}

func (s *Service) adminTaskView(ctx context.Context, taskID string, now time.Time) (model.AdminTask, error) {
	tm := s.tasks()
	tm.mu.Lock()
	_, running := tm.running[taskID]
	var fixedCopy *model.AdminTaskRun
	if run, ok := tm.fixedLast[taskID]; ok && run != nil {
		copied := *run
		fixedCopy = &copied
	}
	tm.mu.Unlock()
	var lastRun *model.AdminTaskRun
	if taskFixed(taskID) {
		lastRun = fixedCopy
	} else {
		stored, err := s.store.GetLastFinishedTaskRun(ctx, taskID)
		if err != nil {
			return model.AdminTask{}, model.NewError("storage_failed", "load task run history failed")
		}
		lastRun = stored
	}
	task := model.AdminTask{
		ID:        taskID,
		Schedule:  s.adminTaskScheduleJSON(taskID),
		Running:   running,
		LastRun:   lastRun,
		NextRunAt: s.adminTaskNextRun(taskID, now),
	}
	if taskID == model.TaskBackup && !s.BackupDirectoryAvailable() {
		code := "no_backup_folder"
		task.Unavailable = &code
	}
	return task, nil
}

// GetAdminTasks returns all five fixed tasks for admins.
func (s *Service) GetAdminTasks(ctx context.Context, actor model.User) (model.AdminTaskList, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminTaskList{}, model.ErrForbidden
	}
	now := s.tasks().now()
	ids := []string{
		model.TaskBackup, model.TaskRecovery, model.TaskNotifications,
		model.TaskCheckFiles, model.TaskClearNotifications,
	}
	tasks := make([]model.AdminTask, 0, len(ids))
	for _, id := range ids {
		task, err := s.adminTaskView(ctx, id, now)
		if err != nil {
			return model.AdminTaskList{}, err
		}
		tasks = append(tasks, task)
	}
	return model.AdminTaskList{Tasks: tasks}, nil
}

// RunAdminTask starts a manual run (202) of one task; mutable tasks execute
// asynchronously and store run history.
func (s *Service) RunAdminTask(ctx context.Context, actor model.User, taskID string, meta RequestMeta) error {
	if !actor.IsInstanceAdmin {
		return model.ErrForbidden
	}
	if !taskIDValid(taskID) {
		return model.NewError("not_found", "task not found")
	}
	if taskID == model.TaskBackup && !s.BackupDirectoryAvailable() {
		return model.NewError("no_backup_folder", "backup folder is not available")
	}
	actorCopy := actor
	scheduled := false
	return s.startTask(taskID, &actorCopy, meta, scheduled)
}

// startTask reserves the running flag for taskID and starts its goroutine.
func (s *Service) startTask(taskID string, actor *model.User, meta RequestMeta, scheduled bool) error {
	tm := s.tasks()
	tm.mu.Lock()
	if tm.stopping {
		tm.mu.Unlock()
		return model.NewError("task_running", "server is stopping")
	}
	if _, exists := tm.running[taskID]; exists {
		tm.mu.Unlock()
		return model.NewError("task_running", "task is already running")
	}
	parent := tm.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	tm.running[taskID] = cancel
	tm.wg.Add(1)
	tm.mu.Unlock()
	go func() {
		defer tm.wg.Done()
		defer func() {
			tm.mu.Lock()
			delete(tm.running, taskID)
			tm.mu.Unlock()
			cancel()
		}()
		if taskFixed(taskID) {
			s.executeFixedTask(ctx, taskID, actor, meta, scheduled)
			return
		}
		if taskID == model.TaskBackup || taskID == model.TaskCheckFiles {
			select {
			case tm.storageSem <- struct{}{}:
				defer func() { <-tm.storageSem }()
			case <-ctx.Done():
				return
			}
		}
		s.executeMutableTask(ctx, taskID, actor, meta, scheduled)
	}()
	return nil
}

func taskDBContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), taskRunDBCleanupTimeout)
}

func taskErrorCode(ctx context.Context, err error) string {
	if ctx != nil && ctx.Err() != nil {
		return "interrupted"
	}
	if err == nil {
		return ""
	}
	if code := model.Code(err); code != "" {
		if code == "context canceled" || code == "context deadline exceeded" {
			return "interrupted"
		}
		return code
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "interrupted"
	}
	return "storage_failed"
}

func (s *Service) recordTaskAudit(ctx context.Context, action string, actor *model.User, meta RequestMeta, metadata map[string]any, now time.Time) {
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	event := audit.Event{
		Action:    action,
		ScopeType: audit.ScopeSystem,
		Origin:    origin,
		IPAddress: meta.IPAddress,
		Metadata:  metadata,
		CreatedAt: now.UTC(),
	}
	if actor != nil {
		event.ActorID = audit.Ptr(actor.ID)
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskRunDBCleanupTimeout)
	defer cancel()
	if err := s.store.RecordAuditEvent(auditCtx, event); err != nil {
		slog.Warn("record task audit event failed", "action", action, "error", err)
	}
}

type mutableTaskOutcome struct {
	summary      map[string]any
	auditAction  string
	auditDetails map[string]any
	err          error
}

func (s *Service) executeMutableTask(ctx context.Context, taskID string, actor *model.User, meta RequestMeta, scheduled bool) {
	tm := s.tasks()
	startedAt := tm.now()
	dbCtx, cancel := taskDBContext(ctx)
	runID, err := s.store.StartTaskRun(dbCtx, taskID, startedAt)
	cancel()
	if err != nil {
		slog.Warn("start task run record failed", "task", taskID, "error", err)
		return
	}
	var outcome mutableTaskOutcome
	switch taskID {
	case model.TaskBackup:
		outcome = s.runBackupTask(ctx)
	case model.TaskCheckFiles:
		outcome = s.runCheckFilesTask(ctx)
	case model.TaskClearNotifications:
		outcome = s.runClearNotificationsTask(ctx)
	}
	result := "ok"
	errorCode := ""
	summary := outcome.summary
	auditAction := outcome.auditAction
	auditDetails := outcome.auditDetails
	if outcome.err != nil {
		result = "failed"
		errorCode = taskErrorCode(ctx, outcome.err)
		summary = nil
		if taskID == model.TaskBackup {
			auditAction = "backup.failed"
			auditDetails = map[string]any{"code": errorCode}
		} else {
			auditAction = ""
			auditDetails = nil
		}
	}
	finishedAt := tm.now()
	finishCtx, finishCancel := taskDBContext(ctx)
	if err := s.store.FinishTaskRun(finishCtx, runID, taskID, finishedAt, result, errorCode, summary); err != nil {
		slog.Warn("finish task run record failed", "task", taskID, "error", err)
	}
	if auditAction != "" {
		auditActor := actor
		if scheduled {
			auditActor = nil
		}
		s.recordTaskAudit(finishCtx, auditAction, auditActor, meta, auditDetails, finishedAt)
	}
	finishCancel()
}

func (s *Service) runBackupTask(ctx context.Context) mutableTaskOutcome {
	root := s.tasks().configuredBackupDir()
	if !backupDirWritable(root) {
		return mutableTaskOutcome{err: model.NewError("no_backup_folder", "backup folder is not available")}
	}
	settings := s.currentServerSettings()
	keep := settings.Tasks.Backup.Keep
	if keep < serverconfig.MinTaskKeep || keep > serverconfig.MaxTaskKeep {
		keep = serverconfig.DefaultTaskBackupKeep
	}
	now := s.tasks().now()
	backupTime := now
	var backupDir string
	for attempt := 0; attempt < 60; attempt++ {
		candidate := filepath.Join(root, backup.OnlineBackupFolderName(backupTime))
		if _, statErr := os.Lstat(candidate); os.IsNotExist(statErr) {
			backupDir = candidate
			break
		}
		backupTime = backupTime.Add(time.Second)
	}
	if backupDir == "" {
		return mutableTaskOutcome{err: model.NewError("backup_exists", "backup destination is not available")}
	}
	dataDir := filepath.Dir(s.gitRoot)
	createOnline := backup.CreateOnline
	if tm := s.tasks(); tm.createOnlineBackup != nil {
		createOnline = tm.createOnlineBackup
	}
	created, err := createOnline(ctx, backup.OnlineCreateOptions{
		DataDir: dataDir, BackupDir: backupDir, Objects: s.objects, Now: backupTime,
	})
	if err != nil {
		code := taskErrorCode(ctx, err)
		return mutableTaskOutcome{
			auditAction:  "backup.failed",
			auditDetails: map[string]any{"code": code},
			err:          err,
		}
	}
	if _, verifyErr := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); verifyErr != nil {
		s.removeNewBackupFolder(backupDir)
		code := taskErrorCode(ctx, verifyErr)
		return mutableTaskOutcome{
			auditAction:  "backup.failed",
			auditDetails: map[string]any{"code": code},
			err:          verifyErr,
		}
	}
	retention, cleanupErr := backup.CleanupOnlineBackupRoot(root, keep)
	if cleanupErr != nil {
		slog.Warn("cleanup old backups failed", "error", cleanupErr)
	}
	sizeBytes, sizeErr := backup.OnlineBackupDirectorySize(backupDir)
	if sizeErr != nil {
		slog.Warn("measure backup size failed", "backupDir", backupDir, "error", sizeErr)
	}
	return mutableTaskOutcome{
		summary:      map[string]any{"size_bytes": sizeBytes, "kept": retention.Kept},
		auditAction:  "backup.created",
		auditDetails: map[string]any{"inventoryHash": created.Manifest.InventoryHash, "formatVersion": created.Manifest.FormatVersion},
	}
}

func (s *Service) removeNewBackupFolder(dir string) {
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return
	}
	if !backup.OwnedOnlineBackupDirectory(dir) {
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		slog.Warn("remove unverified backup folder failed", "dir", dir, "error", err)
	}
}

func (s *Service) runCheckFilesTask(ctx context.Context) mutableTaskOutcome {
	referenced, err := s.store.ListReferencedObjectSHAs(ctx)
	if err != nil {
		return mutableTaskOutcome{err: model.NewError("storage_failed", "list object references failed")}
	}
	listed, err := s.objects.List(ctx)
	if err != nil {
		return mutableTaskOutcome{err: model.NewError("storage_failed", "list object storage failed")}
	}
	all := map[string]struct{}{}
	for sha := range referenced {
		if sha != "" {
			all[sha] = struct{}{}
		}
	}
	for _, info := range listed {
		if info.SHA256 != "" {
			all[info.SHA256] = struct{}{}
		}
	}
	shas := make([]string, 0, len(all))
	for sha := range all {
		shas = append(shas, sha)
	}
	sort.Strings(shas)
	damaged := 0
	for _, sha := range shas {
		if err := ctx.Err(); err != nil {
			return mutableTaskOutcome{err: err}
		}
		reader, openErr := s.objects.Open(ctx, sha)
		if openErr != nil {
			if ctx.Err() != nil {
				return mutableTaskOutcome{err: ctx.Err()}
			}
			if errors.Is(openErr, objstore.ErrObjectNotFound) || errors.Is(openErr, os.ErrPermission) {
				damaged++
				continue
			}
			return mutableTaskOutcome{err: model.NewError("storage_failed", "open stored object failed")}
		}
		hasher := sha256.New()
		_, copyErr := copyHashWithContext(ctx, hasher, reader)
		_ = reader.Close()
		if copyErr != nil {
			if ctx.Err() != nil {
				return mutableTaskOutcome{err: ctx.Err()}
			}
			damaged++
			continue
		}
		if hex.EncodeToString(hasher.Sum(nil)) != sha {
			damaged++
		}
	}
	summary := map[string]any{"files": len(shas), "damaged": damaged}
	outcome := mutableTaskOutcome{summary: summary}
	if damaged > 0 {
		outcome.auditAction = "check_files.damaged"
		outcome.auditDetails = map[string]any{"files": len(shas), "damaged": damaged}
	}
	return outcome
}

func copyHashWithContext(ctx context.Context, dst io.Writer, src io.Reader) (int64, error) {
	buffer := make([]byte, 64<<10)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, readErr := src.Read(buffer)
		if n > 0 {
			written, writeErr := dst.Write(buffer[:n])
			total += int64(written)
			if writeErr != nil {
				return total, writeErr
			}
		}
		if readErr == io.EOF {
			return total, nil
		}
		if readErr != nil {
			return total, readErr
		}
	}
}

func (s *Service) runClearNotificationsTask(ctx context.Context) mutableTaskOutcome {
	if err := ctx.Err(); err != nil {
		return mutableTaskOutcome{err: err}
	}
	cutoff := s.tasks().now().Add(-90 * 24 * time.Hour)
	deleted, err := s.store.DeleteReadNotificationsBefore(ctx, cutoff)
	if err != nil {
		return mutableTaskOutcome{err: model.NewError("storage_failed", "delete old read notifications failed")}
	}
	return mutableTaskOutcome{summary: map[string]any{"deleted": deleted}}
}

func (s *Service) executeFixedTask(ctx context.Context, taskID string, actor *model.User, meta RequestMeta, scheduled bool) {
	startedAt := s.tasks().now()
	var err error
	switch taskID {
	case model.TaskRecovery:
		_, err = s.RunRecovery(ctx, RecoveryOptions{
			Now: s.tasks().now(), IntentStaleAfter: taskStaleIntentAge, OrphanGrace: taskOrphanObjectGrace,
		})
	case model.TaskNotifications:
		_, err = s.DispatchNotifications(ctx, s.tasks().now(), taskNotificationBatch)
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	finishedAt := s.tasks().now()
	run := &model.AdminTaskRun{
		StartedAt:  formatTaskTime(startedAt),
		FinishedAt: formatTaskTime(finishedAt),
		Result:     "ok",
		Summary:    nil,
	}
	if err != nil {
		run.Result = "failed"
		code := taskErrorCode(ctx, err)
		run.Error = &code
	}
	tm := s.tasks()
	tm.mu.Lock()
	tm.fixedLast[taskID] = run
	tm.mu.Unlock()
}

// StartTaskCoordinator starts the recovery/notifications loops and the mutable
// task scheduler. It synchronously recovers interrupted records and runs the
// initial recovery pass before returning (preserving server startup semantics).
func (s *Service) StartTaskCoordinator(ctx context.Context) {
	tm := s.tasks()
	tm.mu.Lock()
	if tm.started {
		tm.mu.Unlock()
		return
	}
	tm.started = true
	tm.stopping = false
	baseCtx, cancel := context.WithCancel(ctx)
	tm.baseCtx = baseCtx
	tm.baseCancel = cancel
	tm.mu.Unlock()

	startupNow := tm.now()
	recoverCtx, recoverCancel := taskDBContext(baseCtx)
	if err := s.store.MarkInterruptedTaskRuns(recoverCtx, startupNow); err != nil {
		slog.Warn("mark interrupted task runs failed", "error", err)
	}
	recoverCancel()
	// Initial recovery pass before HTTP starts listening; this is the startup
	// reconciliation pass, not a scheduled/manual task run, so it does not
	// become the in-memory recovery task last_run.
	s.runStartupRecovery(baseCtx, startupNow)
	s.prepareMissedScheduledRuns(baseCtx, startupNow)

	launch := func(fn func()) {
		tm.wg.Add(1)
		go func() {
			defer tm.wg.Done()
			fn()
		}()
	}
	launch(func() { s.runFixedLoop(baseCtx, model.TaskRecovery, taskRecoveryInterval) })
	launch(func() { s.runFixedLoop(baseCtx, model.TaskNotifications, taskNotificationInterval) })
	launch(func() { s.runTaskSchedulerLoop(baseCtx) })
}

// StopTaskCoordinator cancels running tasks and waits up to timeout for them
// to record interrupted and clean up staging.
func (s *Service) StopTaskCoordinator(timeout time.Duration) error {
	tm := s.tasks()
	tm.mu.Lock()
	tm.stopping = true
	cancel := tm.baseCancel
	runningCancels := make([]context.CancelFunc, 0, len(tm.running))
	for _, taskCancel := range tm.running {
		runningCancels = append(runningCancels, taskCancel)
	}
	tm.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, taskCancel := range runningCancels {
		taskCancel()
	}
	done := make(chan struct{})
	go func() {
		tm.wg.Wait()
		close(done)
	}()
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		return context.DeadlineExceeded
	}
}

func (s *Service) runFixedLoop(ctx context.Context, taskID string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.taskIsRunning(taskID) {
				continue
			}
			_ = s.startTask(taskID, nil, RequestMeta{}, true)
		}
	}
}

func (s *Service) runTaskSchedulerLoop(ctx context.Context) {
	ticker := time.NewTicker(taskSchedulerTick)
	defer ticker.Stop()
	tm := s.tasks()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tickScheduledRuns(ctx, tm.now())
		case <-tm.wakeCh:
			s.tickScheduledRuns(ctx, tm.now())
		}
	}
}

func (s *Service) wakeTaskScheduler() {
	tm := s.tasks()
	select {
	case tm.wakeCh <- struct{}{}:
	default:
	}
}

func (s *Service) prepareMissedScheduledRuns(ctx context.Context, startupNow time.Time) {
	tm := s.tasks()
	settings := s.currentServerSettings()
	loc := TaskScheduleLocation(settings)
	for _, taskID := range []string{model.TaskBackup, model.TaskCheckFiles, model.TaskClearNotifications} {
		schedule := mutableTaskScheduleFor(settings.Tasks, taskID)
		if schedule.Every == "never" || schedule.Every == "" {
			continue
		}
		lastHandled, hasState, err := s.store.GetTaskScheduleState(ctx, taskID)
		if err != nil {
			slog.Warn("load task schedule state failed", "task", taskID, "error", err)
			continue
		}
		hasReference := hasState
		if lastRun, runErr := s.store.GetLastFinishedTaskRun(ctx, taskID); runErr == nil && lastRun != nil {
			if parsed, parseErr := time.Parse(time.RFC3339Nano, lastRun.StartedAt); parseErr == nil {
				runTime := parsed.UTC()
				if !hasReference || runTime.After(lastHandled) {
					lastHandled = runTime
					hasReference = true
				}
			}
		}
		latest, ok := LatestTaskOccurrence(startupNow, schedule, loc)
		missed := false
		if ok && (!hasReference || latest.After(lastHandled)) {
			missed = true
		}
		if missed {
			tm.mu.Lock()
			tm.pendingCatchup[taskID] = startupNow.Add(taskMissedCatchupDelay)
			tm.mu.Unlock()
			if err := s.store.SetTaskScheduleState(ctx, taskID, startupNow); err != nil {
				slog.Warn("store task schedule state failed", "task", taskID, "error", err)
			}
			continue
		}
		if !hasReference {
			if err := s.store.SetTaskScheduleState(ctx, taskID, startupNow); err != nil {
				slog.Warn("store task schedule state failed", "task", taskID, "error", err)
			}
		}
	}
}

func mutableTaskScheduleFor(tasks serverconfig.Tasks, taskID string) serverconfig.TaskSchedule {
	switch taskID {
	case model.TaskBackup:
		return tasks.Backup
	case model.TaskCheckFiles:
		return tasks.CheckFiles
	case model.TaskClearNotifications:
		return tasks.ClearNotifications
	default:
		return serverconfig.TaskSchedule{}
	}
}

func (s *Service) tickScheduledRuns(ctx context.Context, now time.Time) {
	tm := s.tasks()
	settings := s.currentServerSettings()
	loc := TaskScheduleLocation(settings)
	nowUTC := now.UTC()
	for _, taskID := range []string{model.TaskBackup, model.TaskCheckFiles, model.TaskClearNotifications} {
		schedule := mutableTaskScheduleFor(settings.Tasks, taskID)
		if schedule.Every == "never" || schedule.Every == "" {
			tm.mu.Lock()
			delete(tm.pendingCatchup, taskID)
			tm.mu.Unlock()
			continue
		}
		// Catch-up after a missed run starts once, ten minutes after startup.
		tm.mu.Lock()
		catchupAt, hasCatchup := tm.pendingCatchup[taskID]
		tm.mu.Unlock()
		if hasCatchup && !nowUTC.Before(catchupAt) {
			if err := s.startTask(taskID, nil, RequestMeta{}, true); err == nil {
				tm.mu.Lock()
				delete(tm.pendingCatchup, taskID)
				tm.mu.Unlock()
				if err := s.store.SetTaskScheduleState(ctx, taskID, nowUTC); err != nil {
					slog.Warn("store task schedule state failed", "task", taskID, "error", err)
				}
			} else if model.Code(err) != "task_running" {
				slog.Warn("start missed task failed", "task", taskID, "error", err)
			}
			continue
		}
		lastHandled, hasState, err := s.store.GetTaskScheduleState(ctx, taskID)
		if err != nil {
			slog.Warn("load task schedule state failed", "task", taskID, "error", err)
			continue
		}
		latest, ok := LatestTaskOccurrence(nowUTC, schedule, loc)
		if !ok || (hasState && !latest.After(lastHandled)) {
			continue
		}
		if err := s.startTask(taskID, nil, RequestMeta{}, true); err != nil {
			if model.Code(err) != "task_running" {
				slog.Warn("start scheduled task failed", "task", taskID, "error", err)
			}
			continue
		}
		if err := s.store.SetTaskScheduleState(ctx, taskID, latest); err != nil {
			slog.Warn("store task schedule state failed", "task", taskID, "error", err)
		}
	}
}

// UpdateAdminTaskSchedule validates and saves one mutable task schedule in one
// server.yaml commit, records audit for the acting admin, and wakes the
// coordinator so the new schedule takes effect immediately.
func (s *Service) UpdateAdminTaskSchedule(ctx context.Context, actor model.User, taskID string, input TaskScheduleInput, meta RequestMeta) (model.AdminTask, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminTask{}, model.ErrForbidden
	}
	if !taskIDValid(taskID) {
		return model.AdminTask{}, model.NewError("not_found", "task not found")
	}
	if taskFixed(taskID) {
		return model.AdminTask{}, model.NewError("task_fixed", "task schedule is fixed")
	}
	if s.serverConfig == nil {
		return model.AdminTask{}, model.NewError("storage_failed", "server settings are not configured")
	}
	every := strings.TrimSpace(input.Every)
	at := strings.TrimSpace(input.At)
	if every == "" || at == "" {
		return model.AdminTask{}, model.NewErrorWithDetails("invalid_request", "every and at are required", map[string]any{"field": "schedule"})
	}
	if taskID == model.TaskBackup {
		if input.Keep == nil {
			return model.AdminTask{}, model.NewErrorWithDetails("invalid_request", "keep is required", map[string]any{"field": "tasks.backup.keep"})
		}
		if *input.Keep < serverconfig.MinTaskKeep || *input.Keep > serverconfig.MaxTaskKeep {
			return model.AdminTask{}, model.NewErrorWithDetails("invalid_request", "keep must be between 1 and 30", map[string]any{"field": "tasks.backup.keep"})
		}
	} else if input.Keep != nil {
		return model.AdminTask{}, model.NewErrorWithDetails("invalid_request", "keep is only allowed for backup", map[string]any{"field": "keep"})
	}
	tasks := s.serverConfig.Settings().Tasks
	switch taskID {
	case model.TaskBackup:
		tasks.Backup = serverconfig.TaskSchedule{Every: every, At: at, Keep: *input.Keep}
	case model.TaskCheckFiles:
		tasks.CheckFiles = serverconfig.TaskSchedule{Every: every, At: at}
	case model.TaskClearNotifications:
		tasks.ClearNotifications = serverconfig.TaskSchedule{Every: every, At: at}
	}
	result, err := s.serverConfig.UpdateTasks(ctx, actor, tasks)
	if err != nil {
		return model.AdminTask{}, err
	}
	if result.Changed {
		if err := s.recordAdminSettingsAudit(ctx, actor, "server.settings_updated", result.Changes, meta); err != nil {
			return model.AdminTask{}, err
		}
		now := s.tasks().now()
		if err := s.store.SetTaskScheduleState(ctx, taskID, now); err != nil {
			return model.AdminTask{}, model.NewError("storage_failed", "store task schedule state failed")
		}
		tm := s.tasks()
		tm.mu.Lock()
		delete(tm.pendingCatchup, taskID)
		tm.mu.Unlock()
		s.wakeTaskScheduler()
	}
	return s.adminTaskView(ctx, taskID, s.tasks().now())
}

func (s *Service) runStartupRecovery(ctx context.Context, now time.Time) {
	if _, err := s.RunRecovery(ctx, RecoveryOptions{
		Now: now, IntentStaleAfter: taskStaleIntentAge, OrphanGrace: taskOrphanObjectGrace,
	}); err != nil && ctx.Err() == nil {
		slog.Warn("initial recovery pass failed", "error", err)
	}
}
