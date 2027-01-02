package service

import (
	"context"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/model"
)

func findAdminTaskForTest(t *testing.T, fx *taskTestFixture, id string) model.AdminTask {
	t.Helper()
	list, err := fx.svc.GetAdminTasks(context.Background(), fx.user)
	if err != nil {
		t.Fatalf("GetAdminTasks: %v", err)
	}
	for _, task := range list.Tasks {
		if task.ID == id {
			return task
		}
	}
	t.Fatalf("task %s not found in %+v", id, list.Tasks)
	return model.AdminTask{}
}

func TestAdminTaskLastSuccessNeverRunOnlyGoodGoodThenFailed(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	list, err := fx.svc.GetAdminTasks(ctx, fx.user)
	if err != nil || len(list.Tasks) != 5 {
		t.Fatalf("initial tasks = %+v err=%v", list, err)
	}
	for _, task := range list.Tasks {
		if task.LastRun != nil || task.LastSuccess != nil {
			t.Fatalf("never-run task %s has last_run=%+v last_success=%+v", task.ID, task.LastRun, task.LastSuccess)
		}
	}

	// Only good backup run.
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); err != nil {
		t.Fatal(err)
	}
	waitTaskIdle(t, fx.svc, model.TaskBackup, 20*time.Second)
	task := findAdminTaskForTest(t, fx, model.TaskBackup)
	if task.LastRun == nil || task.LastRun.Result != "ok" ||
		task.LastSuccess == nil || task.LastSuccess.Result != "ok" ||
		task.LastSuccess.StartedAt != task.LastRun.StartedAt || task.LastSuccess.FinishedAt != task.LastRun.FinishedAt {
		t.Fatalf("only-good backup last_run=%+v last_success=%+v", task.LastRun, task.LastSuccess)
	}
	goodStarted := task.LastSuccess.StartedAt

	// A failed run after the good one keeps last_success pointing at the good run.
	tm := fx.svc.tasks()
	oldCreate := tm.createOnlineBackup
	tm.createOnlineBackup = func(context.Context, backup.OnlineCreateOptions) (backup.CreateResult, error) {
		return backup.CreateResult{}, model.NewError("storage_failed", "forced backup failure")
	}
	defer func() { tm.createOnlineBackup = oldCreate }()
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); err != nil {
		t.Fatal(err)
	}
	waitTaskIdle(t, fx.svc, model.TaskBackup, 20*time.Second)
	task = findAdminTaskForTest(t, fx, model.TaskBackup)
	if task.LastRun == nil || task.LastRun.Result != "failed" || task.LastRun.Error == nil || *task.LastRun.Error != "storage_failed" {
		t.Fatalf("failed backup last_run = %+v", task.LastRun)
	}
	if task.LastSuccess == nil || task.LastSuccess.Result != "ok" || task.LastSuccess.StartedAt != goodStarted {
		t.Fatalf("last_success after failed backup = %+v, want previous ok starting %s", task.LastSuccess, goodStarted)
	}

	// Fixed task successful manual run also populates last_success from memory.
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskNotifications, taskMeta()); err != nil {
		t.Fatal(err)
	}
	waitTaskIdle(t, fx.svc, model.TaskNotifications, 10*time.Second)
	fixed := findAdminTaskForTest(t, fx, model.TaskNotifications)
	if fixed.LastRun == nil || fixed.LastRun.Result != "ok" || fixed.LastSuccess == nil || fixed.LastSuccess.Result != "ok" {
		t.Fatalf("fixed notifications last_run=%+v last_success=%+v", fixed.LastRun, fixed.LastSuccess)
	}
}

func TestTaskRunRetentionKeepsNewestSuccessfulRun(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	base := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	run := func(offset time.Duration, result string, summary map[string]any) {
		t.Helper()
		start := base.Add(offset)
		id, err := fx.st.StartTaskRun(ctx, model.TaskClearNotifications, start)
		if err != nil {
			t.Fatal(err)
		}
		if err := fx.st.FinishTaskRun(ctx, id, model.TaskClearNotifications, start.Add(time.Second), result, "", summary); err != nil {
			t.Fatal(err)
		}
	}
	run(0, "ok", map[string]any{"deleted": 1})
	run(time.Hour, "ok", map[string]any{"deleted": 2})
	for i := 0; i < 35; i++ {
		run(time.Duration(i+2)*time.Hour, "failed", nil)
	}
	runs, err := fx.st.ListTaskRuns(ctx, model.TaskClearNotifications)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 31 {
		t.Fatalf("stored runs = %d, want newest ok + newest 30 failures = 31", len(runs))
	}
	okCount := 0
	for _, stored := range runs {
		if stored.Result != "ok" {
			continue
		}
		okCount++
		if deleted, _ := stored.Summary["deleted"].(float64); deleted != 2 {
			t.Fatalf("retained ok run summary=%+v, want the newer ok (deleted=2)", stored.Summary)
		}
	}
	if okCount != 1 {
		t.Fatalf("retained ok runs = %d, want only newest ok", okCount)
	}
	success, err := fx.st.GetLastSuccessfulTaskRun(ctx, model.TaskClearNotifications)
	if err != nil || success == nil || success.Result != "ok" {
		t.Fatalf("last success = %+v err=%v", success, err)
	}
	if deleted, _ := success.Summary["deleted"].(float64); deleted != 2 {
		t.Fatalf("last success summary = %+v, want deleted=2", success.Summary)
	}
	last, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskClearNotifications)
	if err != nil || last == nil || last.Result != "failed" {
		t.Fatalf("last run = %+v err=%v, want newest failed", last, err)
	}
	// Other task histories are untouched.
	other, err := fx.st.ListTaskRuns(ctx, model.TaskBackup)
	if err != nil || len(other) != 0 {
		t.Fatalf("other task runs=%+v err=%v", other, err)
	}
}

func TestTaskLastSuccessSurvivesInterruptedRestart(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	started := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)
	id, err := fx.st.StartTaskRun(ctx, model.TaskClearNotifications, started)
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.FinishTaskRun(ctx, id, model.TaskClearNotifications, started.Add(time.Second), "ok", "", map[string]any{"deleted": 4}); err != nil {
		t.Fatal(err)
	}
	interruptedStarted := started.Add(2 * time.Hour)
	if _, err := fx.st.StartTaskRun(ctx, model.TaskClearNotifications, interruptedStarted); err != nil {
		t.Fatal(err)
	}
	// Startup recovery marks unfinished runs failed/interrupted.
	if err := fx.st.MarkInterruptedTaskRuns(ctx, interruptedStarted.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	task := findAdminTaskForTest(t, fx, model.TaskClearNotifications)
	if task.LastRun == nil || task.LastRun.Result != "failed" || task.LastRun.Error == nil || *task.LastRun.Error != "interrupted" {
		t.Fatalf("interrupted last_run = %+v", task.LastRun)
	}
	if task.LastSuccess == nil || task.LastSuccess.Result != "ok" || task.LastSuccess.StartedAt != started.Format(time.RFC3339Nano) {
		t.Fatalf("interrupted restart last_success = %+v, want earlier ok", task.LastSuccess)
	}
}

func TestTaskLastSuccessFromExistingRowsBeforeChange(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	oldStart := "2027-01-01T08:00:00Z"
	oldFinish := "2027-01-01T08:00:05Z"
	if _, err := fx.db.ExecContext(ctx,
		`INSERT INTO task_runs (task_id, started_at, finished_at, result, error, summary_json)
		 VALUES ('backup', ?, ?, 'ok', NULL, '{"kept":5,"size_bytes":123}')`,
		oldStart, oldFinish,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.db.ExecContext(ctx,
		`INSERT INTO task_runs (task_id, started_at, finished_at, result, error, summary_json)
		 VALUES ('backup', '2027-01-01T09:00:00Z', '2027-01-01T09:00:01Z', 'failed', 'storage_failed', 'null')`,
	); err != nil {
		t.Fatal(err)
	}
	task := findAdminTaskForTest(t, fx, model.TaskBackup)
	if task.LastRun == nil || task.LastRun.Result != "failed" || task.LastRun.Error == nil || *task.LastRun.Error != "storage_failed" {
		t.Fatalf("existing last_run = %+v", task.LastRun)
	}
	if task.LastSuccess == nil || task.LastSuccess.Result != "ok" || task.LastSuccess.StartedAt != oldStart ||
		task.LastSuccess.FinishedAt != oldFinish || task.LastSuccess.Error != nil || task.LastSuccess.Summary == nil {
		t.Fatalf("existing last_success = %+v", task.LastSuccess)
	}
	if kept, _ := task.LastSuccess.Summary["kept"].(float64); kept != 5 {
		t.Fatalf("existing last_success summary = %+v", task.LastSuccess.Summary)
	}
}
