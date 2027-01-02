package service

import (
	"context"
	"sync"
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

func TestBackupAvailabilityConcurrentCallersWaitForOneCheck(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tm := fx.svc.tasks()
	var calls int32
	tm.availTimeout = 2 * time.Second
	tm.availProbeFunc = func(string) bool {
		atomic.AddInt32(&calls, 1)
		time.Sleep(200 * time.Millisecond)
		return true
	}
	const callers = 10
	start := make(chan struct{})
	results := make(chan bool, callers)
	for i := 0; i < callers; i++ {
		go func() {
			<-start
			results <- fx.svc.backupAvailableCached(ctx)
		}()
	}
	close(start)
	for i := 0; i < callers; i++ {
		if !<-results {
			t.Fatalf("caller %d got unavailable during a 200ms healthy check", i)
		}
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("checks started = %d, want exactly 1", got)
	}
	if !fx.svc.backupAvailableCached(ctx) || atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("cached healthy result wrong or re-probed: calls=%d", calls)
	}
}

func TestBackupStartsWhileAnotherCallerChecksFolder(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tm := fx.svc.tasks()
	var calls int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	tm.availTimeout = 5 * time.Second
	tm.availProbeFunc = func(string) bool {
		atomic.AddInt32(&calls, 1)
		once.Do(func() { close(started) })
		<-release
		return true
	}
	checkDone := make(chan bool, 1)
	go func() { checkDone <- fx.svc.backupAvailableCached(ctx) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("folder check did not start")
	}
	backupErr := make(chan error, 1)
	go func() {
		backupErr <- fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta())
	}()
	time.Sleep(80 * time.Millisecond)
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("a second folder check started while the first was running: calls=%d", got)
	}
	close(release)
	if err := <-backupErr; err != nil {
		t.Fatalf("RunAdminTask backup: %v", err)
	}
	if !<-checkDone {
		t.Fatal("concurrent caller got unavailable")
	}
	waitTaskIdle(t, fx.svc, model.TaskBackup, 20*time.Second)
	run, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskBackup)
	if err != nil || run == nil || run.Result != "ok" {
		t.Fatalf("backup run = %+v err=%v, want ok while another caller was checking", run, err)
	}
}

func TestBackupAvailabilityCancelledCallerKeepsAnswerValid(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tm := fx.svc.tasks()
	var calls int32
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	tm.availTimeout = 5 * time.Second
	tm.availProbeFunc = func(string) bool {
		atomic.AddInt32(&calls, 1)
		once.Do(func() { close(started) })
		<-release
		return true
	}
	firstDone := make(chan bool, 1)
	go func() { firstDone <- fx.svc.backupAvailableCached(ctx) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("folder check did not start")
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancelledDone := make(chan bool, 1)
	go func() { cancelledDone <- fx.svc.backupAvailableCached(cancelCtx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if <-cancelledDone {
		t.Fatal("cancelled caller reported available")
	}
	tm.availMu.Lock()
	if tm.availHas && !tm.availValue {
		tm.availMu.Unlock()
		t.Fatal("cancelled caller wrote unavailable into kept answer")
	}
	tm.availMu.Unlock()
	otherDone := make(chan bool, 1)
	go func() { otherDone <- fx.svc.backupAvailableCached(ctx) }()
	close(release)
	if !<-firstDone || !<-otherDone {
		t.Fatal("other callers did not receive available after check completed")
	}
	if !fx.svc.backupAvailableCached(ctx) {
		t.Fatal("kept answer is not available after check completed")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("checks started = %d, want exactly 1", got)
	}
}
