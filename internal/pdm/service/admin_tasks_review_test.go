package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
)

func writeOwnedFolder(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, backup.OnlineMarkerFile), []byte("parametron-pdm-online-backup-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBackupTaskRemovesOwnedStagingBeforeCreateAndSpaceCheck(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tasks := fx.manager.Settings().Tasks
	tasks.Backup = serverconfig.TaskSchedule{Every: "never", At: "02:30", Keep: 2}
	if _, err := fx.manager.UpdateTasks(ctx, fx.user, tasks); err != nil {
		t.Fatal(err)
	}
	staleOwned := filepath.Join(fx.backupDir, ".parametron-backup-staging-20240101T000000Z-0123456789ab")
	writeOwnedFolder(t, staleOwned)
	if err := os.WriteFile(filepath.Join(staleOwned, "big.bin"), []byte("half backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleForeign := filepath.Join(fx.backupDir, ".parametron-backup-staging-20240101T000001Z-0123456789ab")
	if err := os.MkdirAll(staleForeign, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleForeign, "keep.txt"), []byte("no marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkTarget := filepath.Join(t.TempDir(), "staging-target")
	writeOwnedFolder(t, symlinkTarget)
	staleSymlink := filepath.Join(fx.backupDir, ".parametron-backup-staging-20240101T000002Z-0123456789ab")
	if err := os.Symlink(symlinkTarget, staleSymlink); err != nil {
		t.Fatal(err)
	}
	tm := fx.svc.tasks()
	checkedBeforeCreate := false
	oldSeam := tm.createOnlineBackup
	defer func() { tm.createOnlineBackup = oldSeam }()
	tm.createOnlineBackup = func(callCtx context.Context, opts backup.OnlineCreateOptions) (backup.CreateResult, error) {
		if _, err := os.Lstat(staleOwned); !os.IsNotExist(err) {
			t.Errorf("owned stale staging still exists when CreateOnline/space check starts: %v", err)
		}
		if _, err := os.Stat(staleForeign); err != nil {
			t.Errorf("foreign staging without marker removed: %v", err)
		}
		if _, err := os.Lstat(staleSymlink); err != nil {
			t.Errorf("symlink staging removed: %v", err)
		}
		checkedBeforeCreate = true
		return backup.CreateOnline(callCtx, opts)
	}
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); err != nil {
		t.Fatal(err)
	}
	waitTaskIdle(t, fx.svc, model.TaskBackup, 15*time.Second)
	run, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskBackup)
	if err != nil || run == nil || run.Result != "ok" {
		t.Fatalf("backup run = %+v err=%v", run, err)
	}
	if !checkedBeforeCreate {
		t.Fatal("backup did not reach CreateOnline")
	}
	for _, path := range []string{staleForeign, filepath.Join(staleForeign, "keep.txt"), staleSymlink, symlinkTarget} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("must remain path %s missing: %v", path, err)
		}
	}
}

func TestBackupKeepAlwaysProtectsNewBackupAndCountsIt(t *testing.T) {
	for _, tc := range []struct {
		name        string
		keep        int
		futureNames []string
		wantKept    int
	}{
		{"keep1_future2028", 1, []string{"parametron-backup-20280101T000000Z"}, 1},
		{"keep2_two_future", 2, []string{"parametron-backup-20280101T000000Z", "parametron-backup-20290101T000000Z"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newTaskTestFixture(t)
			ctx := context.Background()
			tasks := fx.manager.Settings().Tasks
			tasks.Backup = serverconfig.TaskSchedule{Every: "never", At: "02:30", Keep: tc.keep}
			if _, err := fx.manager.UpdateTasks(ctx, fx.user, tasks); err != nil {
				t.Fatal(err)
			}
			for _, future := range tc.futureNames {
				writeOwnedFolder(t, filepath.Join(fx.backupDir, future))
			}
			fakeNow := time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)
			fx.svc.tasks().nowFn = func() time.Time { return fakeNow }
			if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); err != nil {
				t.Fatal(err)
			}
			waitTaskIdle(t, fx.svc, model.TaskBackup, 15*time.Second)
			run, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskBackup)
			if err != nil || run == nil || run.Result != "ok" {
				t.Fatalf("backup run = %+v err=%v", run, err)
			}
			if kept, _ := run.Summary["kept"].(float64); kept != float64(tc.wantKept) {
				t.Fatalf("kept=%v want %d summary=%+v", run.Summary["kept"], tc.wantKept, run.Summary)
			}
			if size, _ := run.Summary["size_bytes"].(float64); size <= 0 {
				t.Fatalf("size_bytes=%v want >0", run.Summary["size_bytes"])
			}
			newName := backup.OnlineBackupFolderName(fakeNow)
			if _, err := os.Stat(filepath.Join(fx.backupDir, newName)); err != nil {
				t.Fatalf("new backup %s was deleted: %v", newName, err)
			}
			sortedFuture := append([]string(nil), tc.futureNames...)
			sort.Strings(sortedFuture)
			// keep counts the new backup, so only the newest keep-1 future folders remain.
			for i, future := range sortedFuture {
				_, statErr := os.Stat(filepath.Join(fx.backupDir, future))
				shouldKeep := i >= len(sortedFuture)-(tc.keep-1)
				if shouldKeep && statErr != nil {
					t.Fatalf("future folder %s should be kept: %v", future, statErr)
				}
				if !shouldKeep && !os.IsNotExist(statErr) {
					t.Fatalf("future folder %s should be deleted: %v", future, statErr)
				}
			}
		})
	}
}

func TestBackupSizeReadFailureFailsRunAndKeepsOldBackups(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tasks := fx.manager.Settings().Tasks
	tasks.Backup = serverconfig.TaskSchedule{Every: "never", At: "02:30", Keep: 1}
	if _, err := fx.manager.UpdateTasks(ctx, fx.user, tasks); err != nil {
		t.Fatal(err)
	}
	oldFuture := filepath.Join(fx.backupDir, "parametron-backup-20280101T000000Z")
	writeOwnedFolder(t, oldFuture)
	tm := fx.svc.tasks()
	tm.nowFn = func() time.Time { return time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC) }
	tm.onlineBackupSize = func(string) (int64, error) { return 0, errors.New("size read failed") }
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); err != nil {
		t.Fatal(err)
	}
	waitTaskIdle(t, fx.svc, model.TaskBackup, 15*time.Second)
	run, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskBackup)
	if err != nil || run == nil || run.Result != "failed" || run.Error == nil || *run.Error != "storage_failed" {
		t.Fatalf("size failure run = %+v err=%v, want failed storage_failed", run, err)
	}
	if _, err := os.Stat(oldFuture); err != nil {
		t.Fatalf("old backup deleted on size failure: %v", err)
	}
}

type errorReadCloser struct{ err error }

func (r *errorReadCloser) Read([]byte) (int, error) { return 0, r.err }
func (r *errorReadCloser) Close() error             { return nil }

type scriptedObjectStore struct {
	*objstore.Local
	descType     string
	listExtra    []objstore.Info
	openMissing  map[string]bool
	openFailures map[string]int
	readFailures map[string]int
	mu           sync.Mutex
}

func (w *scriptedObjectStore) Describe() objstore.StorageDescription {
	kind := w.descType
	if kind == "" {
		kind = "local"
	}
	return objstore.StorageDescription{Type: kind}
}

func (w *scriptedObjectStore) List(ctx context.Context) ([]objstore.Info, error) {
	infos, err := w.Local.List(ctx)
	if err != nil {
		return nil, err
	}
	infos = append(infos, w.listExtra...)
	return infos, nil
}

func (w *scriptedObjectStore) Open(ctx context.Context, sha string) (io.ReadCloser, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.openMissing[sha] {
		return nil, objstore.ErrObjectNotFound
	}
	if w.openFailures[sha] > 0 {
		w.openFailures[sha]--
		return nil, errors.New("temporary open error")
	}
	if w.readFailures[sha] > 0 {
		w.readFailures[sha]--
		return &errorReadCloser{err: errors.New("temporary read error")}, nil
	}
	return w.Local.Open(ctx, sha)
}

func newTaskServiceWithStore(t *testing.T, fx *taskTestFixture, store objstore.Store) *Service {
	t.Helper()
	svc := New(fx.st, fx.gitRoot, store, objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL))
	svc.ConfigureServerSettings(fx.manager)
	svc.ConfigureTaskBackupDir(fx.backupDir)
	t.Cleanup(func() { _ = svc.StopTaskCoordinator(5 * time.Second) })
	return svc
}

func insertLFSRow(t *testing.T, fx *taskTestFixture, repoID int64, digest string, size int) {
	t.Helper()
	if _, err := fx.db.ExecContext(context.Background(),
		`INSERT INTO lfs_objects (repo_id, sha256, size_bytes, storage_key, created_at) VALUES (?, ?, ?, ?, ?)`,
		repoID, digest, size, digest, time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatalf("insert lfs row: %v", err)
	}
}

func TestCheckFilesMissingRechecksDatabaseAndReadErrorsRetryPerBackend(t *testing.T) {
	ctx := context.Background()
	// (a) Missing files re-check the database; unreferenced vanished objects are not damaged.
	t.Run("missing_rechecks_database", func(t *testing.T) {
		fx := newTaskTestFixture(t)
		project, err := fx.svc.CreateProject(ctx, fx.user, CreateProjectInput{Slug: "work", Name: "Work"}, taskMeta())
		if err != nil {
			t.Fatal(err)
		}
		repo, err := fx.svc.CreateRepository(ctx, fx.user, project.Slug, CreateRepositoryInput{Slug: "main"}, taskMeta())
		if err != nil {
			t.Fatal(err)
		}
		missingNeeded := sha256.Sum256([]byte("needed-missing"))
		neededDigest := hex.EncodeToString(missingNeeded[:])
		insertLFSRow(t, fx, repo.ID, neededDigest, 10)
		missing := map[string]bool{neededDigest: true}
		extra := make([]objstore.Info, 0, 5)
		for i := 0; i < 5; i++ {
			sum := sha256.Sum256([]byte{byte(i), 'e', 'x', 't', 'r', 'a'})
			digest := hex.EncodeToString(sum[:])
			extra = append(extra, objstore.Info{SHA256: digest, SizeBytes: 5})
			missing[digest] = true
		}
		wrapped := &scriptedObjectStore{Local: fx.objects, descType: "local", listExtra: extra, openMissing: missing}
		svc := newTaskServiceWithStore(t, fx, wrapped)
		if err := svc.RunAdminTask(ctx, fx.user, model.TaskCheckFiles, taskMeta()); err != nil {
			t.Fatal(err)
		}
		waitTaskIdle(t, svc, model.TaskCheckFiles, 10*time.Second)
		run, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskCheckFiles)
		if err != nil || run == nil || run.Result != "ok" {
			t.Fatalf("run=%+v err=%v", run, err)
		}
		if damaged, _ := run.Summary["damaged"].(float64); damaged != 1 {
			t.Fatalf("damaged=%v want 1 (only referenced missing) summary=%+v", run.Summary["damaged"], run.Summary)
		}
	})

	// (b) A transient local read error is retried once and succeeds.
	t.Run("local_read_retry_succeeds", func(t *testing.T) {
		fx := newTaskTestFixture(t)
		project, _ := fx.svc.CreateProject(ctx, fx.user, CreateProjectInput{Slug: "work", Name: "Work"}, taskMeta())
		repo, _ := fx.svc.CreateRepository(ctx, fx.user, project.Slug, CreateRepositoryInput{Slug: "main"}, taskMeta())
		content := []byte("retry content")
		sum := sha256.Sum256(content)
		digest := hex.EncodeToString(sum[:])
		if _, err := fx.objects.Put(ctx, digest, strings.NewReader(string(content))); err != nil {
			t.Fatal(err)
		}
		insertLFSRow(t, fx, repo.ID, digest, len(content))
		wrapped := &scriptedObjectStore{Local: fx.objects, descType: "local", readFailures: map[string]int{digest: 1}}
		svc := newTaskServiceWithStore(t, fx, wrapped)
		if err := svc.RunAdminTask(ctx, fx.user, model.TaskCheckFiles, taskMeta()); err != nil {
			t.Fatal(err)
		}
		waitTaskIdle(t, svc, model.TaskCheckFiles, 10*time.Second)
		run, _ := fx.st.GetLastFinishedTaskRun(ctx, model.TaskCheckFiles)
		if run == nil || run.Result != "ok" {
			t.Fatalf("run=%+v", run)
		}
		if damaged, _ := run.Summary["damaged"].(float64); damaged != 0 {
			t.Fatalf("transient error counted damaged: %+v", run.Summary)
		}
	})

	// (c) Local read error after the retry counts as damaged.
	t.Run("local_read_twice_damaged", func(t *testing.T) {
		fx := newTaskTestFixture(t)
		project, _ := fx.svc.CreateProject(ctx, fx.user, CreateProjectInput{Slug: "work", Name: "Work"}, taskMeta())
		repo, _ := fx.svc.CreateRepository(ctx, fx.user, project.Slug, CreateRepositoryInput{Slug: "main"}, taskMeta())
		content := []byte("local broken")
		sum := sha256.Sum256(content)
		digest := hex.EncodeToString(sum[:])
		if _, err := fx.objects.Put(ctx, digest, strings.NewReader(string(content))); err != nil {
			t.Fatal(err)
		}
		insertLFSRow(t, fx, repo.ID, digest, len(content))
		wrapped := &scriptedObjectStore{Local: fx.objects, descType: "local", readFailures: map[string]int{digest: 2}}
		svc := newTaskServiceWithStore(t, fx, wrapped)
		if err := svc.RunAdminTask(ctx, fx.user, model.TaskCheckFiles, taskMeta()); err != nil {
			t.Fatal(err)
		}
		waitTaskIdle(t, svc, model.TaskCheckFiles, 10*time.Second)
		run, _ := fx.st.GetLastFinishedTaskRun(ctx, model.TaskCheckFiles)
		if run == nil || run.Result != "ok" {
			t.Fatalf("run=%+v", run)
		}
		if damaged, _ := run.Summary["damaged"].(float64); damaged != 1 {
			t.Fatalf("local double read error damaged=%v want 1 summary=%+v", run.Summary["damaged"], run.Summary)
		}
	})

	// (d) Remote (S3) read error after the retry fails the run with storage_failed.
	t.Run("remote_read_twice_fails", func(t *testing.T) {
		fx := newTaskTestFixture(t)
		project, _ := fx.svc.CreateProject(ctx, fx.user, CreateProjectInput{Slug: "work", Name: "Work"}, taskMeta())
		repo, _ := fx.svc.CreateRepository(ctx, fx.user, project.Slug, CreateRepositoryInput{Slug: "main"}, taskMeta())
		content := []byte("remote broken")
		sum := sha256.Sum256(content)
		digest := hex.EncodeToString(sum[:])
		if _, err := fx.objects.Put(ctx, digest, strings.NewReader(string(content))); err != nil {
			t.Fatal(err)
		}
		insertLFSRow(t, fx, repo.ID, digest, len(content))
		wrapped := &scriptedObjectStore{Local: fx.objects, descType: "s3", readFailures: map[string]int{digest: 2}}
		svc := newTaskServiceWithStore(t, fx, wrapped)
		if err := svc.RunAdminTask(ctx, fx.user, model.TaskCheckFiles, taskMeta()); err != nil {
			t.Fatal(err)
		}
		waitTaskIdle(t, svc, model.TaskCheckFiles, 10*time.Second)
		run, _ := fx.st.GetLastFinishedTaskRun(ctx, model.TaskCheckFiles)
		if run == nil || run.Result != "failed" || run.Error == nil || *run.Error != "storage_failed" {
			t.Fatalf("remote read failure run=%+v want failed storage_failed", run)
		}
	})
}

func TestConcurrentScheduleChangesDoNotLoseOne(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	for iteration := 0; iteration < 5; iteration++ {
		barrier := make(chan struct{})
		errs := make(chan error, 2)
		atBackup := "01:1" + string(rune('0'+iteration))
		atCheck := "02:2" + string(rune('0'+iteration))
		go func() {
			<-barrier
			keep := 3
			_, err := fx.svc.UpdateAdminTaskSchedule(ctx, fx.user, model.TaskBackup, TaskScheduleInput{Every: "day", At: atBackup, Keep: &keep}, taskMeta())
			errs <- err
		}()
		go func() {
			<-barrier
			_, err := fx.svc.UpdateAdminTaskSchedule(ctx, fx.user, model.TaskCheckFiles, TaskScheduleInput{Every: "day", At: atCheck}, taskMeta())
			errs <- err
		}()
		close(barrier)
		for i := 0; i < 2; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("iteration %d: %v", iteration, err)
			}
		}
		tasks := fx.manager.Settings().Tasks
		if tasks.Backup.At != atBackup || tasks.CheckFiles.At != atCheck {
			t.Fatalf("iteration %d lost schedule change: backup=%+v check=%+v", iteration, tasks.Backup, tasks.CheckFiles)
		}
	}
	// A full settings save preserves the tasks found inside the lock.
	stale := serverconfig.BuiltinSettings()
	revision := fx.manager.Snapshot().Revision
	if _, err := fx.svc.UpdateAdminSettings(ctx, fx.user, revision, stale, taskMeta()); err != nil {
		t.Fatalf("UpdateAdminSettings with stale tasks: %v", err)
	}
	tasks := fx.manager.Settings().Tasks
	if tasks.Backup.Every != "day" || tasks.Backup.At != "01:14" || tasks.CheckFiles.At != "02:24" {
		t.Fatalf("settings save reset tasks: %+v", tasks)
	}
}

func TestMissedRunMarkedHandledOnlyWhenRunStartsAcrossRestart(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tasks := fx.manager.Settings().Tasks
	tasks.ClearNotifications = serverconfig.TaskSchedule{Every: "day", At: "02:30"}
	if _, err := fx.manager.UpdateTasks(ctx, fx.user, tasks); err != nil {
		t.Fatal(err)
	}
	firstStartup := time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC)
	fx.svc.prepareMissedScheduledRuns(ctx, firstStartup)
	fx.svc.tasks().mu.Lock()
	firstPending, hasFirst := fx.svc.tasks().pendingCatchup[model.TaskClearNotifications]
	fx.svc.tasks().mu.Unlock()
	if !hasFirst || !firstPending.due.Equal(firstStartup.Add(10*time.Minute)) {
		t.Fatalf("first pending=%v has=%v", firstPending, hasFirst)
	}
	if _, hasState, err := fx.st.GetTaskScheduleState(ctx, model.TaskClearNotifications); err != nil || hasState {
		t.Fatalf("missed run marked handled at startup: hasState=%v err=%v", hasState, err)
	}
	// Restart at 08:05 before the catch-up starts: still missed, now due 08:15.
	second := newTaskServiceWithStore(t, fx, fx.objects)
	nowSecond := time.Date(2027, 1, 1, 8, 5, 0, 0, time.UTC)
	second.tasks().nowFn = func() time.Time { return nowSecond }
	second.prepareMissedScheduledRuns(ctx, nowSecond)
	second.tasks().mu.Lock()
	secondPending, hasSecond := second.tasks().pendingCatchup[model.TaskClearNotifications]
	second.tasks().mu.Unlock()
	if !hasSecond || !secondPending.due.Equal(nowSecond.Add(10*time.Minute)) {
		t.Fatalf("second pending=%v has=%v", secondPending, hasSecond)
	}
	second.tickScheduledRuns(ctx, time.Date(2027, 1, 1, 8, 14, 0, 0, time.UTC))
	if second.taskIsRunning(model.TaskClearNotifications) {
		t.Fatal("missed catch-up started before its due time")
	}
	if runs, _ := fx.st.ListTaskRuns(ctx, model.TaskClearNotifications); len(runs) != 0 {
		t.Fatalf("unexpected run before due: %+v", runs)
	}
	startAt := time.Date(2027, 1, 1, 8, 15, 0, 0, time.UTC)
	second.tickScheduledRuns(ctx, startAt)
	waitTaskIdle(t, second, model.TaskClearNotifications, 10*time.Second)
	runs, err := fx.st.ListTaskRuns(ctx, model.TaskClearNotifications)
	if err != nil || len(runs) != 1 || runs[0].Result != "ok" {
		t.Fatalf("runs=%+v err=%v", runs, err)
	}
	handled, hasHandled, err := fx.st.GetTaskScheduleState(ctx, model.TaskClearNotifications)
	if err != nil || !hasHandled || handled.Before(startAt) {
		t.Fatalf("handled state=%v has=%v err=%v, want marked at run start", handled, hasHandled, err)
	}
	third := newTaskServiceWithStore(t, fx, fx.objects)
	third.prepareMissedScheduledRuns(ctx, startAt.Add(5*time.Minute))
	third.tasks().mu.Lock()
	_, hasThird := third.tasks().pendingCatchup[model.TaskClearNotifications]
	third.tasks().mu.Unlock()
	if hasThird {
		t.Fatal("second restart re-scheduled an already handled run")
	}
}

func TestNormalScheduledRunCancelsWaitingMissedCatchup(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tasks := fx.manager.Settings().Tasks
	tasks.ClearNotifications = serverconfig.TaskSchedule{Every: "day", At: "02:30"}
	if _, err := fx.manager.UpdateTasks(ctx, fx.user, tasks); err != nil {
		t.Fatal(err)
	}
	startup := time.Date(2027, 1, 1, 2, 25, 0, 0, time.UTC)
	fx.svc.prepareMissedScheduledRuns(ctx, startup)
	fx.svc.tasks().mu.Lock()
	pending, hasPending := fx.svc.tasks().pendingCatchup[model.TaskClearNotifications]
	fx.svc.tasks().mu.Unlock()
	if !hasPending || !pending.due.Equal(startup.Add(10*time.Minute)) {
		t.Fatalf("pending=%v has=%v", pending, hasPending)
	}
	fx.svc.tickScheduledRuns(ctx, time.Date(2027, 1, 1, 2, 30, 0, 0, time.UTC))
	waitTaskIdle(t, fx.svc, model.TaskClearNotifications, 10*time.Second)
	runs, _ := fx.st.ListTaskRuns(ctx, model.TaskClearNotifications)
	if len(runs) != 1 || runs[0].Result != "ok" {
		t.Fatalf("normal run results=%+v", runs)
	}
	fx.svc.tasks().mu.Lock()
	_, stillPending := fx.svc.tasks().pendingCatchup[model.TaskClearNotifications]
	fx.svc.tasks().mu.Unlock()
	if stillPending {
		t.Fatal("normal run did not cancel waiting missed catch-up")
	}
	fx.svc.tickScheduledRuns(ctx, time.Date(2027, 1, 1, 2, 35, 0, 0, time.UTC))
	time.Sleep(50 * time.Millisecond)
	runs, _ = fx.st.ListTaskRuns(ctx, model.TaskClearNotifications)
	if len(runs) != 1 {
		t.Fatalf("waiting catch-up ran after normal run: %+v", runs)
	}
}

func TestBackupAvailabilityCacheAndTimedProbe(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tm := fx.svc.tasks()
	current := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	tm.nowFn = func() time.Time { return current }
	calls := 0
	tm.availProbeFunc = func(string) bool { calls++; return true }
	tm.availTimeout = 200 * time.Millisecond
	if !fx.svc.backupAvailableCached(ctx) || calls != 1 {
		t.Fatalf("first cached probe ok=%v calls=%d", true, calls)
	}
	if !fx.svc.backupAvailableCached(ctx) || calls != 1 {
		t.Fatalf("second cached probe reused answer: calls=%d", calls)
	}
	// A fresh run ignores the cached true value and checks again.
	tm.availProbeFunc = func(string) bool { return false }
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); model.Code(err) != "no_backup_folder" {
		t.Fatalf("fresh run check code=%q err=%v", model.Code(err), err)
	}
	current = current.Add(31 * time.Second)
	tm.availProbeFunc = func(string) bool { calls++; return false }
	if fx.svc.backupAvailableCached(ctx) || calls != 2 {
		t.Fatalf("cache did not expire after 30s: calls=%d", calls)
	}
	// A hanging probe gives up after the timeout and reports unavailable.
	tm.invalidateAvailCache()
	release := make(chan struct{})
	tm.availProbeFunc = func(string) bool { <-release; return true }
	tm.availTimeout = 100 * time.Millisecond
	start := time.Now()
	if fx.svc.backupAvailableCached(ctx) {
		t.Fatal("hanging probe reported available")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("hanging probe blocked for %v", elapsed)
	}
	close(release)
}
