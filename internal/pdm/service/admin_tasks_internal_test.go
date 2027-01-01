package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

type taskTestFixture struct {
	svc       *Service
	st        *store.Store
	db        *storage.DB
	user      model.User
	dataDir   string
	gitRoot   string
	objRoot   string
	objects   *objstore.Local
	backupDir string
	manager   *serverconfig.Manager
}

func newTaskTestFixture(t *testing.T) *taskTestFixture {
	t.Helper()
	dataDir := t.TempDir()
	db, err := storage.Open(filepath.Join(dataDir, "pdm.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	st := store.New(db)
	user, err := st.EnsureBootstrapUser(context.Background(), "admin", "admin@parametron.local")
	if err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	gitRoot := filepath.Join(dataDir, "git")
	if err := os.MkdirAll(gitRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	objRoot := filepath.Join(dataDir, "objects")
	objects := objstore.NewLocal(objRoot)
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	svc := New(st, gitRoot, objects, presigner)
	manager := serverconfig.Load(context.Background(), dataDir, nil)
	svc.ConfigureServerSettings(manager)
	backupDir := t.TempDir()
	svc.ConfigureTaskBackupDir(backupDir)
	t.Cleanup(func() { _ = svc.StopTaskCoordinator(5 * time.Second) })
	return &taskTestFixture{
		svc: svc, st: st, db: db, user: user, dataDir: dataDir, gitRoot: gitRoot,
		objRoot: objRoot, objects: objects, backupDir: backupDir, manager: manager,
	}
}

func taskMeta() RequestMeta {
	return RequestMeta{Origin: audit.OriginAPI, IPAddress: "127.0.0.1"}
}

func waitTaskIdle(t *testing.T, svc *Service, taskID string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !svc.taskIsRunning(taskID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("task %s did not finish", taskID)
}

func TestTaskScheduleDSTSkippedAndRepeatedRunsOnce(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	daily := serverconfig.TaskSchedule{Every: "day", At: "02:30"}
	// Spring forward: 2027-03-28 02:00 -> 03:00, 02:30 is skipped and runs once at 03:00.
	beforeSpring := time.Date(2027, 3, 27, 12, 0, 0, 0, loc)
	next, ok := NextTaskOccurrence(beforeSpring, daily, loc)
	if !ok {
		t.Fatal("no spring occurrence")
	}
	if next.UTC() != time.Date(2027, 3, 28, 1, 0, 0, 0, time.UTC) {
		t.Fatalf("spring forward occurrence = %v (UTC %v), want 03:00 local / 01:00 UTC", next, next.UTC())
	}
	afterSpring, ok := NextTaskOccurrence(next, daily, loc)
	if !ok || afterSpring.UTC() != time.Date(2027, 3, 29, 0, 30, 0, 0, time.UTC) {
		t.Fatalf("next day after spring = %v ok=%v", afterSpring, ok)
	}
	// Fall back: 2027-10-31 03:00 -> 02:00, 02:30 repeats; earliest (CEST, 00:30Z) chosen once.
	beforeFall := time.Date(2027, 10, 30, 12, 0, 0, 0, loc)
	fall, ok := NextTaskOccurrence(beforeFall, daily, loc)
	if !ok {
		t.Fatal("no fall occurrence")
	}
	if fall.UTC() != time.Date(2027, 10, 31, 0, 30, 0, 0, time.UTC) {
		t.Fatalf("fall back occurrence = %v (UTC %v), want earliest 02:30 CEST 00:30 UTC", fall, fall.UTC())
	}
	afterFall, ok := NextTaskOccurrence(fall, daily, loc)
	if !ok || afterFall.UTC() != time.Date(2027, 11, 1, 1, 30, 0, 0, time.UTC) {
		t.Fatalf("next after fall back = %v ok=%v, want next day 02:30 CET", afterFall, ok)
	}
	atSecondRepeated := time.Date(2027, 10, 31, 2, 45, 0, 0, loc)
	latest, ok := LatestTaskOccurrence(atSecondRepeated, daily, loc)
	if !ok || latest.UTC() != fall.UTC() {
		t.Fatalf("latest around repeated time = %v ok=%v, want first occurrence %v", latest, ok, fall.UTC())
	}
	sunday := serverconfig.TaskSchedule{Every: "sunday", At: "02:30"}
	monday := time.Date(2027, 3, 29, 12, 0, 0, 0, loc)
	nextSunday, ok := NextTaskOccurrence(monday, sunday, loc)
	if !ok || nextSunday.In(loc).Weekday() != time.Sunday {
		t.Fatalf("sunday next = %v ok=%v", nextSunday, ok)
	}

	// Cairo: DST gap at midnight 2027-04-30 00:00 -> 01:00; daily 00:30 still
	// runs once at the first valid instant after the gap.
	cairo, err := time.LoadLocation("Africa/Cairo")
	if err != nil {
		t.Fatal(err)
	}
	cairoDaily := serverconfig.TaskSchedule{Every: "day", At: "00:30"}
	cairoNext, ok := NextTaskOccurrence(time.Date(2027, 4, 29, 12, 0, 0, 0, cairo), cairoDaily, cairo)
	if !ok {
		t.Fatal("no Cairo occurrence")
	}
	cairoLocal := cairoNext.In(cairo)
	if cairoLocal.Year() != 2027 || cairoLocal.Month() != time.April || cairoLocal.Day() != 30 ||
		cairoLocal.Hour() != 1 || cairoLocal.Minute() != 0 {
		t.Fatalf("Cairo 2027-04-30 00:30 occurrence = %v (local %v), want 2027-04-30 01:00 local", cairoNext, cairoLocal)
	}

	// Santiago: DST gap at midnight Sunday 2027-09-05 00:00 -> 01:00; weekly
	// Sunday 00:30 must run that week once, not skip to the next Sunday.
	santiago, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	santiagoSunday := serverconfig.TaskSchedule{Every: "sunday", At: "00:30"}
	santiagoNext, ok := NextTaskOccurrence(time.Date(2027, 8, 30, 12, 0, 0, 0, santiago), santiagoSunday, santiago)
	if !ok {
		t.Fatal("no Santiago occurrence")
	}
	santiagoLocal := santiagoNext.In(santiago)
	if santiagoLocal.Year() != 2027 || santiagoLocal.Month() != time.September || santiagoLocal.Day() != 5 ||
		santiagoLocal.Hour() != 1 || santiagoLocal.Minute() != 0 || santiagoLocal.Weekday() != time.Sunday {
		t.Fatalf("Santiago 2027-09-05 00:30 occurrence = %v (local %v), want 2027-09-05 01:00 local Sunday", santiagoNext, santiagoLocal)
	}
}

func TestMissedScheduledRunStartsOnceTenMinutesAfterStartup(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tasks := fx.manager.Settings().Tasks
	tasks.ClearNotifications = serverconfig.TaskSchedule{Every: "day", At: "02:30"}
	if _, err := fx.manager.UpdateTasks(ctx, fx.user, tasks); err != nil {
		t.Fatalf("UpdateTasks: %v", err)
	}
	startup := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	// No schedule state exists yet: the 02:30 occurrence was missed while off.
	fx.svc.prepareMissedScheduledRuns(ctx, startup)
	tm := fx.svc.tasks()
	tm.mu.Lock()
	catchup, pending := tm.pendingCatchup[model.TaskClearNotifications]
	tm.mu.Unlock()
	if !pending || !catchup.due.Equal(startup.Add(10*time.Minute)) {
		t.Fatalf("catch-up pending=%v at=%v, want startup+10m", pending, catchup.due)
	}
	fx.svc.tickScheduledRuns(ctx, startup.Add(9*time.Minute))
	if fx.svc.taskIsRunning(model.TaskClearNotifications) {
		t.Fatal("missed run started before 10 minutes")
	}
	fx.svc.tickScheduledRuns(ctx, startup.Add(10*time.Minute))
	waitTaskIdle(t, fx.svc, model.TaskClearNotifications, 5*time.Second)
	runs, err := fx.st.ListTaskRuns(ctx, model.TaskClearNotifications)
	if err != nil || len(runs) != 1 || runs[0].Result != "ok" {
		t.Fatalf("missed runs = %+v err=%v, want one ok run", runs, err)
	}
	fx.svc.tickScheduledRuns(ctx, startup.Add(11*time.Minute))
	time.Sleep(30 * time.Millisecond)
	runs, _ = fx.st.ListTaskRuns(ctx, model.TaskClearNotifications)
	if len(runs) != 1 {
		t.Fatalf("missed run repeated: %+v", runs)
	}
}

func TestBackupTaskRetentionOnlyOwnedFoldersAfterVerifiedBackup(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tasks := fx.manager.Settings().Tasks
	tasks.Backup = serverconfig.TaskSchedule{Every: "never", At: "02:30", Keep: 2}
	if _, err := fx.manager.UpdateTasks(ctx, fx.user, tasks); err != nil {
		t.Fatalf("UpdateTasks: %v", err)
	}
	tm := fx.svc.tasks()
	fakeNow := time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)
	tm.nowFn = func() time.Time { return fakeNow }

	// Foreign/symlink/no-marker/owned staging edge cases.
	foreign := filepath.Join(fx.backupDir, "foreign-folder")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkTarget := filepath.Join(t.TempDir(), "outside-target")
	if err := os.MkdirAll(symlinkTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(symlinkTarget, backup.OnlineMarkerFile), []byte("parametron-pdm-online-backup-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(fx.backupDir, "parametron-backup-20240101T000000Z")
	if err := os.Symlink(symlinkTarget, symlinkPath); err != nil {
		t.Fatal(err)
	}
	noMarker := filepath.Join(fx.backupDir, "parametron-backup-20240101T000001Z")
	if err := os.MkdirAll(noMarker, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noMarker, "data.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	staleOwned := filepath.Join(fx.backupDir, ".parametron-backup-staging-20240101T000000Z-0123456789ab")
	if err := os.MkdirAll(staleOwned, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleOwned, backup.OnlineMarkerFile), []byte("parametron-pdm-online-backup-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleForeign := filepath.Join(fx.backupDir, ".parametron-backup-staging-20240101T000001Z-0123456789ab")
	if err := os.MkdirAll(staleForeign, 0o700); err != nil {
		t.Fatal(err)
	}

	runBackup := func() model.AdminTaskRun {
		if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); err != nil {
			t.Fatalf("RunAdminTask backup: %v", err)
		}
		waitTaskIdle(t, fx.svc, model.TaskBackup, 15*time.Second)
		run, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskBackup)
		if err != nil || run == nil {
			t.Fatalf("last backup run = %+v err=%v", run, err)
		}
		return *run
	}
	var names []string
	for i := 0; i < 3; i++ {
		fakeNow = fakeNow.Add(time.Minute)
		run := runBackup()
		if run.Result != "ok" {
			t.Fatalf("backup run %d = %+v", i, run)
		}
		names = append(names, backup.OnlineBackupFolderName(fakeNow))
		if i == 2 {
			if kept, _ := run.Summary["kept"].(float64); kept != 2 {
				t.Fatalf("summary kept = %v want 2 summary=%+v", run.Summary["kept"], run.Summary)
			}
			if size, _ := run.Summary["size_bytes"].(float64); size <= 0 {
				t.Fatalf("summary size_bytes = %v", run.Summary["size_bytes"])
			}
		}
	}
	if _, err := os.Stat(filepath.Join(fx.backupDir, names[0])); !os.IsNotExist(err) {
		t.Fatalf("oldest owned backup not deleted: %v", err)
	}
	for _, keptName := range names[1:] {
		if _, err := os.Stat(filepath.Join(fx.backupDir, keptName)); err != nil {
			t.Fatalf("kept backup %s missing: %v", keptName, err)
		}
	}
	for _, keepPath := range []string{foreign, filepath.Join(foreign, "keep.txt"), symlinkPath, symlinkTarget, noMarker, filepath.Join(noMarker, "data.txt"), staleForeign} {
		if _, err := os.Lstat(keepPath); err != nil {
			t.Fatalf("must-keep path %s removed/missing: %v", keepPath, err)
		}
	}
	info, err := os.Lstat(symlinkPath)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink changed: info=%v err=%v", info, err)
	}
	if _, err := ioStat(staleOwned); !os.IsNotExist(err) {
		t.Fatalf("owned stale staging not cleaned: %v", err)
	}
	var actorID *int64
	var metadata string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT actor_id, metadata_json FROM audit_events WHERE action = 'backup.created' ORDER BY id DESC LIMIT 1`,
	).Scan(&actorID, &metadata); err != nil {
		t.Fatalf("backup.created audit: %v", err)
	}
	if actorID == nil || *actorID != fx.user.ID || !strings.Contains(metadata, `"inventoryHash"`) {
		t.Fatalf("backup.created audit actor=%v metadata=%s", actorID, metadata)
	}
}

func ioStat(path string) (os.FileInfo, error) { return os.Lstat(path) }

func TestBackupFailureNotEnoughSpaceDoesNotDeleteOldBackups(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	tasks := fx.manager.Settings().Tasks
	tasks.Backup = serverconfig.TaskSchedule{Every: "never", At: "02:30", Keep: 1}
	if _, err := fx.manager.UpdateTasks(ctx, fx.user, tasks); err != nil {
		t.Fatalf("UpdateTasks: %v", err)
	}
	tm := fx.svc.tasks()
	fakeNow := time.Date(2027, 1, 1, 1, 0, 0, 0, time.UTC)
	tm.nowFn = func() time.Time { return fakeNow }
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); err != nil {
		t.Fatal(err)
	}
	waitTaskIdle(t, fx.svc, model.TaskBackup, 15*time.Second)
	oldName := backup.OnlineBackupFolderName(fakeNow)
	oldPath := filepath.Join(fx.backupDir, oldName)
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("old backup missing: %v", err)
	}
	tm.mu.Lock()
	tm.createOnlineBackup = func(context.Context, backup.OnlineCreateOptions) (backup.CreateResult, error) {
		return backup.CreateResult{}, model.NewError("not_enough_space", "not enough free space")
	}
	tm.mu.Unlock()
	fakeNow = fakeNow.Add(time.Minute)
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); err != nil {
		t.Fatal(err)
	}
	waitTaskIdle(t, fx.svc, model.TaskBackup, 15*time.Second)
	run, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskBackup)
	if err != nil || run == nil || run.Result != "failed" || run.Error == nil || *run.Error != "not_enough_space" {
		t.Fatalf("failed run = %+v err=%v", run, err)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatalf("older backup deleted on not_enough_space: %v", err)
	}
	var auditCount int
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'backup.failed' AND metadata_json LIKE '%not_enough_space%'`,
	).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("backup.failed audit count=%d err=%v", auditCount, err)
	}
}

func TestCheckFilesDetectsDamagedAndMissingAndAudits(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	project, err := fx.svc.CreateProject(ctx, fx.user, CreateProjectInput{Slug: "work", Name: "Work"}, taskMeta())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := fx.svc.CreateRepository(ctx, fx.user, project.Slug, CreateRepositoryInput{Slug: "main"}, taskMeta())
	if err != nil {
		t.Fatal(err)
	}
	put := func(content string) string {
		sum := sha256.Sum256([]byte(content))
		digest := hex.EncodeToString(sum[:])
		if _, err := fx.objects.Put(ctx, digest, strings.NewReader(content)); err != nil {
			t.Fatalf("put object: %v", err)
		}
		return digest
	}
	good := put("good-content")
	corrupt := put("corrupt-content")
	missingSum := sha256.Sum256([]byte("missing-content"))
	missing := hex.EncodeToString(missingSum[:])
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, item := range []struct {
		sha  string
		size int
	}{{good, len("good-content")}, {corrupt, len("corrupt-content")}, {missing, len("missing-content")}} {
		if _, err := fx.db.ExecContext(ctx,
			`INSERT INTO lfs_objects (repo_id, sha256, size_bytes, storage_key, created_at) VALUES (?, ?, ?, ?, ?)`,
			repo.ID, item.sha, item.size, item.sha, now,
		); err != nil {
			t.Fatalf("insert lfs row: %v", err)
		}
	}
	corruptPath := filepath.Join(fx.objRoot, corrupt[:2], corrupt)
	if err := os.Chmod(corruptPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptPath, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskCheckFiles, taskMeta()); err != nil {
		t.Fatal(err)
	}
	waitTaskIdle(t, fx.svc, model.TaskCheckFiles, 10*time.Second)
	run, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskCheckFiles)
	if err != nil || run == nil || run.Result != "ok" {
		t.Fatalf("check_files run = %+v err=%v", run, err)
	}
	filesChecked, _ := run.Summary["files"].(float64)
	if filesChecked < 3 {
		t.Fatalf("summary files=%v want at least 3 summary=%+v", run.Summary["files"], run.Summary)
	}
	if damaged, _ := run.Summary["damaged"].(float64); damaged != 2 {
		t.Fatalf("summary damaged=%v want 2 summary=%+v", run.Summary["damaged"], run.Summary)
	}
	var actorID *int64
	var metadata string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT actor_id, metadata_json FROM audit_events WHERE action = 'check_files.damaged' ORDER BY id DESC LIMIT 1`,
	).Scan(&actorID, &metadata); err != nil {
		t.Fatalf("check_files.damaged audit: %v", err)
	}
	if actorID == nil || *actorID != fx.user.ID || !strings.Contains(metadata, `"files":14`) || !strings.Contains(metadata, `"damaged":2`) {
		t.Fatalf("damaged audit actor=%v metadata=%s", actorID, metadata)
	}
}

func TestClearNotificationsDeletesOnlyOldRead(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	project, err := fx.svc.CreateProject(ctx, fx.user, CreateProjectInput{Slug: "work", Name: "Work"}, taskMeta())
	if err != nil {
		t.Fatal(err)
	}
	oldRead := time.Now().UTC().Add(-100 * 24 * time.Hour).Format(time.RFC3339Nano)
	recentRead := time.Now().UTC().Add(-10 * 24 * time.Hour).Format(time.RFC3339Nano)
	recentCreated := time.Now().UTC().Add(-10 * 24 * time.Hour).Format(time.RFC3339Nano)
	old := time.Now().UTC().Add(-200 * 24 * time.Hour).Format(time.RFC3339Nano)
	insert := func(eventType string, isRead int, readAt *string, createdAt string) int64 {
		result, err := fx.db.ExecContext(ctx,
			`INSERT INTO notifications (project_id, recipient_user_id, event_type, target_type, target_id, summary_payload_json, is_read, read_at, created_at)
			 VALUES (?, ?, ?, 'work_item', '1', '{}', ?, ?, ?)`,
			project.ID, fx.user.ID, eventType, isRead, readAt, createdAt,
		)
		if err != nil {
			t.Fatalf("insert notification: %v", err)
		}
		id, _ := result.LastInsertId()
		return id
	}
	deleteID := insert("old.read", 1, &oldRead, old)
	insert("recent.read", 1, &recentRead, recentCreated)
	insert("old.unread", 0, nil, old)
	if err := fx.svc.RunAdminTask(ctx, fx.user, model.TaskClearNotifications, taskMeta()); err != nil {
		t.Fatal(err)
	}
	waitTaskIdle(t, fx.svc, model.TaskClearNotifications, 10*time.Second)
	run, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskClearNotifications)
	if err != nil || run == nil || run.Result != "ok" {
		t.Fatalf("clear run = %+v err=%v", run, err)
	}
	if deleted, _ := run.Summary["deleted"].(float64); deleted != 1 {
		t.Fatalf("deleted=%v want 1 summary=%+v", run.Summary["deleted"], run.Summary)
	}
	var deletedCount, remaining int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications WHERE id = ?`, deleteID).Scan(&deletedCount); err != nil || deletedCount != 0 {
		t.Fatalf("old read notification still present count=%d err=%v", deletedCount, err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications`).Scan(&remaining); err != nil || remaining != 2 {
		t.Fatalf("remaining notifications=%d err=%v", remaining, err)
	}
}

func TestTaskRunsKeepLast30AndInterruptedOnShutdown(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	for i := 0; i < 35; i++ {
		id, err := fx.st.StartTaskRun(ctx, model.TaskClearNotifications, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		if err := fx.st.FinishTaskRun(ctx, id, model.TaskClearNotifications, time.Now().UTC(), "ok", "", map[string]any{"deleted": i}); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := fx.st.ListTaskRuns(ctx, model.TaskClearNotifications)
	if err != nil || len(runs) != 30 {
		t.Fatalf("stored runs=%d err=%v want 30", len(runs), err)
	}
	id, err := fx.st.StartTaskRun(ctx, model.TaskBackup, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.st.MarkInterruptedTaskRuns(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	_ = id
	run, err := fx.st.GetLastFinishedTaskRun(ctx, model.TaskBackup)
	if err != nil || run == nil || run.Result != "failed" || run.Error == nil || *run.Error != "interrupted" {
		t.Fatalf("interrupted run = %+v err=%v", run, err)
	}
}

type blockingObjectStore struct {
	objstore.Store
	started chan struct{}
	once    sync.Once
}

func (b *blockingObjectStore) Open(ctx context.Context, sha string) (io.ReadCloser, error) {
	reader, err := b.Store.Open(ctx, sha)
	if err != nil {
		return nil, err
	}
	return &blockingObjectReader{ctx: ctx, reader: reader, started: b.started, once: &b.once}, nil
}

type blockingObjectReader struct {
	ctx     context.Context
	reader  io.ReadCloser
	started chan struct{}
	once    *sync.Once
}

func (r *blockingObjectReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	select {
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	case <-time.After(30 * time.Second):
		return 0, context.DeadlineExceeded
	}
}

func (r *blockingObjectReader) Close() error { return r.reader.Close() }

func TestStopCoordinatorInterruptsRunningBackupAndRemovesStaging(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	project, err := fx.svc.CreateProject(ctx, fx.user, CreateProjectInput{Slug: "work", Name: "Work"}, taskMeta())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := fx.svc.CreateRepository(ctx, fx.user, project.Slug, CreateRepositoryInput{Slug: "main"}, taskMeta())
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("slow object content")
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	if _, err := fx.objects.Put(ctx, digest, strings.NewReader(string(content))); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.db.ExecContext(ctx,
		`INSERT INTO lfs_objects (repo_id, sha256, size_bytes, storage_key, created_at) VALUES (?, ?, ?, ?, ?)`,
		repo.ID, digest, len(content), digest, time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	blocking := &blockingObjectStore{Store: fx.objects, started: make(chan struct{})}
	svc := New(fx.st, fx.gitRoot, blocking, objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL))
	manager := serverconfig.Load(ctx, fx.dataDir, nil)
	svc.ConfigureServerSettings(manager)
	svc.ConfigureTaskBackupDir(fx.backupDir)
	serverCtx, cancelServer := context.WithCancel(context.Background())
	svc.StartTaskCoordinator(serverCtx)
	if err := svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); err != nil {
		t.Fatalf("start backup: %v", err)
	}
	select {
	case <-blocking.started:
	case <-time.After(10 * time.Second):
		cancelServer()
		_ = svc.StopTaskCoordinator(3 * time.Second)
		t.Fatal("backup copy did not reach object read")
	}
	if err := svc.RunAdminTask(ctx, fx.user, model.TaskBackup, taskMeta()); model.Code(err) != "task_running" {
		t.Fatalf("second backup run code=%q err=%v, want task_running", model.Code(err), err)
	}
	if err := svc.RunAdminTask(ctx, fx.user, model.TaskCheckFiles, taskMeta()); err != nil {
		t.Fatalf("check_files must queue behind running backup, got %v", err)
	}
	if !svc.taskIsRunning(model.TaskCheckFiles) {
		t.Fatal("queued check_files task is not marked running")
	}
	time.Sleep(50 * time.Millisecond)
	if runs, err := fx.st.ListTaskRuns(context.Background(), model.TaskCheckFiles); err != nil || len(runs) != 0 {
		t.Fatalf("check_files overlapped backup: runs=%+v err=%v", runs, err)
	}
	start := time.Now()
	cancelServer()
	if err := svc.StopTaskCoordinator(4 * time.Second); err != nil {
		t.Fatalf("StopTaskCoordinator: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("stop took %v, want within a few seconds", elapsed)
	}
	entries, err := os.ReadDir(fx.backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("interrupted backup left folders behind: %+v", entries)
	}
	run, err := fx.st.GetLastFinishedTaskRun(context.Background(), model.TaskBackup)
	if err != nil || run == nil || run.Result != "failed" || run.Error == nil || *run.Error != "interrupted" {
		t.Fatalf("interrupted backup run = %+v err=%v", run, err)
	}
}
