package service

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/model"
)

func TestBackupAvailabilitySingleHangingProbeAndFreshUpdatesCache(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tm := fx.svc.tasks()
	current := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	tm.nowFn = func() time.Time { return current }
	var calls int32
	release := make(chan struct{})
	tm.availProbeFunc = func(string) bool {
		atomic.AddInt32(&calls, 1)
		<-release
		return true
	}
	tm.availTimeout = 80 * time.Millisecond
	if fx.svc.backupAvailableCached(ctx) {
		t.Fatal("hanging first probe reported available")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("first probe calls=%d want 1", got)
	}
	start := time.Now()
	if fx.svc.backupAvailableCached(ctx) || fx.svc.backupAvailableFresh(ctx) {
		t.Fatal("in-flight hanging probe reported available")
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("second/third checks waited for hanging probe: %v", elapsed)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("a second probe was started while one hangs: calls=%d", got)
	}
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fx.svc.backupAvailableCached(ctx) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !fx.svc.backupAvailableCached(ctx) {
		t.Fatal("completed probe did not become available")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("cached result after completion started another probe: calls=%d", got)
	}

	// A fresh check before a run updates the cached answer so GET reflects it.
	tm.invalidateAvailCache()
	tm.availProbeFunc = func(string) bool { atomic.AddInt32(&calls, 1); return true }
	tm.availTimeout = time.Second
	if !fx.svc.backupAvailableCached(ctx) {
		t.Fatal("true probe did not populate cache")
	}
	before := atomic.LoadInt32(&calls)
	tm.availProbeFunc = func(string) bool { atomic.AddInt32(&calls, 1); return false }
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); model.Code(err) != "no_backup_folder" {
		t.Fatalf("fresh run code=%q err=%v, want no_backup_folder", model.Code(err), err)
	}
	afterFresh := atomic.LoadInt32(&calls)
	if afterFresh != before+1 {
		t.Fatalf("fresh run probe calls=%d want %d", afterFresh, before+1)
	}
	if fx.svc.backupAvailableCached(ctx) {
		t.Fatal("GET cache still reports available after fresh 409 no_backup_folder")
	}
	if got := atomic.LoadInt32(&calls); got != afterFresh {
		t.Fatalf("GET after fresh 409 probed again: calls=%d want %d", got, afterFresh)
	}
}

func TestMutableTaskStartedAtIsWhenWorkStarts(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tm := fx.svc.tasks()
	current := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	tm.nowFn = func() time.Time { return current }

	started := make(chan struct{})
	release := make(chan struct{})
	oldCreate := tm.createOnlineBackup
	tm.createOnlineBackup = func(callCtx context.Context, opts backup.OnlineCreateOptions) (backup.CreateResult, error) {
		close(started)
		<-release
		if oldCreate != nil {
			return oldCreate(callCtx, opts)
		}
		return backup.CreateOnline(callCtx, opts)
	}
	defer func() { tm.createOnlineBackup = oldCreate }()
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("backup did not start")
	}
	// check_files waits for the backup storage slot while time advances.
	current = time.Date(2027, 1, 1, 12, 5, 0, 0, time.UTC)
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskCheckFiles, taskMeta()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	current = time.Date(2027, 1, 1, 12, 7, 0, 0, time.UTC)
	close(release)
	waitTaskIdle(t, fx.svc, model.TaskBackup, 15*time.Second)
	waitTaskIdle(t, fx.svc, model.TaskCheckFiles, 15*time.Second)
	backupRun, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskBackup)
	if err != nil || backupRun == nil {
		t.Fatalf("backup run = %+v err=%v", backupRun, err)
	}
	if backupRun.StartedAt != time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano) {
		t.Fatalf("backup started_at = %s want work start 12:00", backupRun.StartedAt)
	}
	checkRun, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskCheckFiles)
	if err != nil || checkRun == nil {
		t.Fatalf("check_files run = %+v err=%v", checkRun, err)
	}
	if checkRun.StartedAt != time.Date(2027, 1, 1, 12, 7, 0, 0, time.UTC).Format(time.RFC3339Nano) {
		t.Fatalf("check_files started_at = %s want work start 12:07 (not 12:05 wait time)", checkRun.StartedAt)
	}
}
