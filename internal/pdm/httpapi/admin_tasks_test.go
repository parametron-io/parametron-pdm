package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
)

func getAdminTasksHTTP(t *testing.T, env testEnv, token string) model.AdminTaskList {
	t.Helper()
	rec := env.request(t, http.MethodGet, "/api/v1/admin/tasks", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET admin tasks status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list model.AdminTaskList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode admin tasks: %v body=%s", err, rec.Body.String())
	}
	return list
}

func findAdminTask(t *testing.T, list model.AdminTaskList, id string) model.AdminTask {
	t.Helper()
	for _, task := range list.Tasks {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("task %s not found in %+v", id, list.Tasks)
	return model.AdminTask{}
}

func waitAdminTaskHTTP(t *testing.T, env testEnv, token, id string, timeout time.Duration) model.AdminTask {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		task := findAdminTask(t, getAdminTasksHTTP(t, env, token), id)
		if !task.Running && task.LastRun != nil {
			return task
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("task %s did not complete", id)
	return model.AdminTask{}
}

func TestAdminTasksHTTPAuthListScheduleRunAndAudit(t *testing.T) {
	env := newTestEnv(t)
	createUserViaHTTP(t, env, "manager", "manager")
	managerSession := loginViaHTTP(t, env, "manager")

	if rec := env.request(t, http.MethodGet, "/api/v1/admin/tasks", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET tasks status=%d", rec.Code)
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/tasks", managerSession.Token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin GET tasks status=%d", rec.Code)
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/tasks/backup/run", managerSession.Token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin POST run status=%d", rec.Code)
	}
	if rec := env.request(t, http.MethodPut, "/api/v1/admin/tasks/backup/schedule", managerSession.Token, map[string]any{
		"every": "day", "at": "02:30", "keep": 7,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin PUT schedule status=%d", rec.Code)
	}

	list := getAdminTasksHTTP(t, env, env.token)
	if len(list.Tasks) != 5 {
		t.Fatalf("tasks=%+v want 5 fixed tasks", list.Tasks)
	}
	if list.Tasks[0].LastRun != nil || list.Tasks[0].LastSuccess != nil {
		t.Fatalf("never-run task has last_run=%+v last_success=%+v", list.Tasks[0].LastRun, list.Tasks[0].LastSuccess)
	}
	backupTask := findAdminTask(t, list, model.TaskBackup)
	if backupTask.LastRun != nil || backupTask.LastSuccess != nil {
		t.Fatalf("initial backup last_run=%+v last_success=%+v", backupTask.LastRun, backupTask.LastSuccess)
	}
	if backupTask.Unavailable == nil || *backupTask.Unavailable != "no_backup_folder" ||
		backupTask.Schedule == nil || backupTask.Schedule.Every != "never" ||
		backupTask.Schedule.At != serverconfig.DefaultTaskBackupAt ||
		backupTask.Schedule.Keep == nil || *backupTask.Schedule.Keep != serverconfig.DefaultTaskBackupKeep {
		t.Fatalf("initial backup task = %+v", backupTask)
	}
	recoveryTask := findAdminTask(t, list, model.TaskRecovery)
	if recoveryTask.Schedule != nil || recoveryTask.NextRunAt == nil {
		t.Fatalf("recovery fixed task = %+v", recoveryTask)
	}
	checkTask := findAdminTask(t, list, model.TaskCheckFiles)
	if checkTask.Schedule == nil || checkTask.Schedule.Every != "never" || checkTask.Schedule.Keep != nil {
		t.Fatalf("check_files task = %+v", checkTask)
	}

	// Without a backup folder, manual backup run returns 409 no_backup_folder.
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/tasks/backup/run", env.token, nil); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "no_backup_folder" {
		t.Fatalf("run backup without folder status=%d body=%s", rec.Code, rec.Body.String())
	}
	backupDir := t.TempDir()
	env.service.ConfigureTaskBackupDir(backupDir)
	if task := findAdminTask(t, getAdminTasksHTTP(t, env, env.token), model.TaskBackup); task.Unavailable != nil {
		t.Fatalf("configured backup task unavailable=%v", *task.Unavailable)
	}

	// Fixed schedules cannot be changed.
	if rec := env.request(t, http.MethodPut, "/api/v1/admin/tasks/recovery/schedule", env.token, map[string]any{
		"every": "day", "at": "02:30",
	}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "task_fixed" {
		t.Fatalf("PUT fixed schedule status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPut, "/api/v1/admin/tasks/backup/schedule", env.token, map[string]any{
		"every": "day", "at": "02:30", "keep": 31,
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("invalid keep status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPut, "/api/v1/admin/tasks/check_files/schedule", env.token, map[string]any{
		"every": "day", "at": "03:00", "keep": 5,
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("keep on check_files status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPut, "/api/v1/admin/tasks/unknown/schedule", env.token, map[string]any{
		"every": "day", "at": "02:30",
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown task schedule status=%d", rec.Code)
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/tasks/unknown/run", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown task run status=%d", rec.Code)
	}

	// Valid schedule save creates one server.yaml commit and audit event.
	rec := env.request(t, http.MethodPut, "/api/v1/admin/tasks/backup/schedule", env.token, map[string]any{
		"every": "day", "at": "02:30", "keep": 5,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT backup schedule status=%d body=%s", rec.Code, rec.Body.String())
	}
	var updated model.AdminTask
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode schedule response: %v body=%s", err, rec.Body.String())
	}
	if updated.Schedule == nil || updated.Schedule.Every != "day" || updated.Schedule.At != "02:30" ||
		updated.Schedule.Keep == nil || *updated.Schedule.Keep != 5 || updated.NextRunAt == nil {
		t.Fatalf("updated backup task = %+v", updated)
	}
	if _, err := time.Parse(time.RFC3339Nano, *updated.NextRunAt); err != nil {
		t.Fatalf("next_run_at = %q err=%v", *updated.NextRunAt, err)
	}
	var scheduleAuditCount int
	var auditActor int64
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*), COALESCE(MAX(actor_id), 0) FROM audit_events WHERE action = 'server.settings_updated'`,
	).Scan(&scheduleAuditCount, &auditActor); err != nil || scheduleAuditCount != 1 || auditActor != env.user.ID {
		t.Fatalf("schedule audit count=%d actor=%d err=%v", scheduleAuditCount, auditActor, err)
	}
	repoDir := serverconfig.RepoPath(env.dataDir)
	head, exists, err := gitstore.Head(context.Background(), repoDir, "main")
	if err != nil || !exists {
		t.Fatalf("server-config head exists=%v err=%v", exists, err)
	}
	content, err := gitstore.FileContentAtCommit(context.Background(), repoDir, head, serverconfig.SettingsFile)
	if err != nil || !strings.Contains(string(content), "keep: 5") || !strings.Contains(string(content), "every: day") {
		t.Fatalf("saved server.yaml missing schedule: %s err=%v", content, err)
	}

	// Manual backup run works and stores a completed run with backup audit.
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/tasks/backup/run", env.token, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("POST backup run status=%d body=%s", rec.Code, rec.Body.String())
	}
	done := waitAdminTaskHTTP(t, env, env.token, model.TaskBackup, 15*time.Second)
	if done.LastRun == nil || done.LastRun.Result != "ok" || done.LastRun.Error != nil || done.LastRun.Summary == nil {
		t.Fatalf("completed backup task = %+v", done)
	}
	if done.LastSuccess == nil || done.LastSuccess.Result != "ok" || done.LastSuccess.StartedAt != done.LastRun.StartedAt ||
		done.LastSuccess.FinishedAt != done.LastRun.FinishedAt || done.LastSuccess.Error != nil || done.LastSuccess.Summary == nil {
		t.Fatalf("backup last_success = %+v, want same ok as last_run", done.LastSuccess)
	}
	if _, ok := done.LastRun.Summary["size_bytes"]; !ok {
		t.Fatalf("backup summary missing size_bytes: %+v", done.LastRun.Summary)
	}
	var createdAudit int
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM audit_events WHERE action = 'backup.created' AND actor_id = ?`, env.user.ID,
	).Scan(&createdAudit); err != nil || createdAudit != 1 {
		t.Fatalf("backup.created audit count=%d err=%v", createdAudit, err)
	}

	// Manual fixed task run stores only in memory (no task_runs row).
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/tasks/notifications/run", env.token, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("POST notifications run status=%d body=%s", rec.Code, rec.Body.String())
	}
	fixedDone := waitAdminTaskHTTP(t, env, env.token, model.TaskNotifications, 5*time.Second)
	if fixedDone.LastRun == nil || fixedDone.LastRun.Result != "ok" || fixedDone.Schedule != nil ||
		fixedDone.LastSuccess == nil || fixedDone.LastSuccess.Result != "ok" {
		t.Fatalf("fixed manual run = %+v", fixedDone)
	}
	var storedFixed int
	if err := env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM task_runs WHERE task_id = 'notifications'`).Scan(&storedFixed); err != nil || storedFixed != 0 {
		t.Fatalf("fixed task stored runs=%d err=%v", storedFixed, err)
	}
}

func TestAdminSettingsSavePreservesTaskSchedules(t *testing.T) {
	env := newTestEnv(t)
	rec := env.request(t, http.MethodPut, "/api/v1/admin/tasks/check_files/schedule", env.token, map[string]any{
		"every": "day", "at": "03:15",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT check_files schedule status=%d body=%s", rec.Code, rec.Body.String())
	}
	settingsResp, settingsMap := getAdminSettingsHTTP(t, env, env.token)
	updated := cloneSettingsMap(t, settingsMap)
	updated["company"] = map[string]any{"name": "Acme", "time_zone": "UTC"}
	updated["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 2
	if resp := putAdminSettingsRecorder(t, env, env.token, settingsResp.Revision, updated); resp.code != http.StatusOK {
		t.Fatalf("PUT admin settings status=%d body=%s", resp.code, resp.body)
	}
	task := findAdminTask(t, getAdminTasksHTTP(t, env, env.token), model.TaskCheckFiles)
	if task.Schedule == nil || task.Schedule.Every != "day" || task.Schedule.At != "03:15" {
		t.Fatalf("admin settings save clobbered task schedule: %+v", task.Schedule)
	}
}
