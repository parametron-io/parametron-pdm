package backup_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func TestOnlineBackupRefBarrierWith500RepositoriesWhileCheckingIn(t *testing.T) {
	ctx := context.Background()
	fx := newRichFixture(t)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	var existing int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM repositories`).Scan(&existing); err != nil {
		t.Fatalf("count repositories: %v", err)
	}
	templateDir, err := gitstore.InitBare(ctx, t.TempDir(), 1, "main")
	if err != nil {
		t.Fatalf("InitBare template: %v", err)
	}
	tx, err := fx.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	add := 500 - existing
	if add < 1 {
		add = 1
	}
	for i := 0; i < add; i++ {
		res, err := tx.ExecContext(ctx, `INSERT INTO repositories
			(project_id, slug, name, description, default_branch, visibility, visibility_follows_project,
			 max_file_bytes, delete_merged_branch, is_config_repo, size_measure_mark, created_at, last_change_at)
			VALUES (?, ?, ?, '', 'main', 'private', 0, NULL, 1, 0, 0, ?, ?)`,
			fx.project.ID, fmt.Sprintf("barrier-repo-%03d", i), fmt.Sprintf("barrier-repo-%03d", i), now, now)
		if err != nil {
			tx.Rollback()
			t.Fatalf("insert barrier repo %d: %v", i, err)
		}
		id, _ := res.LastInsertId()
		copyTree(t, templateDir, gitstore.BarePath(filepath.Join(fx.dataDir, "git"), id))
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit barrier seed: %v", err)
	}
	if _, err := fx.svc.CreateBranch(ctx, fx.owner, fx.repo.ID, service.CreateBranchInput{Name: "race", StartPoint: "main"}, backupMeta()); err != nil {
		t.Fatalf("CreateBranch race: %v", err)
	}

	stop := make(chan struct{})
	started := make(chan struct{}, 1)
	var ops atomic.Int64
	var maxLatencyNs atomic.Int64
	var workerWG sync.WaitGroup
	workerWG.Add(1)
	go func() {
		defer workerWG.Done()
		i := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			content := []byte(fmt.Sprintf("race-content-%d\n", i))
			digest := uploadBackupObject(t, fx.objects, content)
			start := time.Now()
			path := fmt.Sprintf("race-%d.txt", i)
			checkout, err := fx.svc.Checkout(ctx, fx.owner, fx.repo.ID, service.CheckoutInput{Branch: "race", Paths: []string{path}}, backupMeta())
			if err != nil {
				t.Errorf("race checkout: %v", err)
				return
			}
			_, err = fx.svc.Checkin(ctx, fx.owner, fx.repo.ID, service.CheckinInput{
				Branch: "race", IdempotencyKey: fmt.Sprintf("race-%d", i), BaseCommitSHA: checkout.BaseCommitSHA,
				Changes: []model.CheckinChange{{Path: path, Action: "add", SHA256: digest}},
			}, backupMeta())
			if err != nil {
				t.Errorf("race checkin: %v", err)
				return
			}
			_, _ = fx.svc.ReleaseLockGroup(ctx, fx.owner, fx.repo.ID, checkout.LockGroupID, backupMeta())
			latency := time.Since(start).Nanoseconds()
			for {
				current := maxLatencyNs.Load()
				if latency <= current || maxLatencyNs.CompareAndSwap(current, latency) {
					break
				}
			}
			i++
			if ops.Add(1) == 1 {
				select {
				case started <- struct{}{}:
				default:
				}
			}
		}
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		close(stop)
		workerWG.Wait()
		t.Fatal("race worker did not complete initial check-in")
	}
	beforeOps := ops.Load()
	backupDir := filepath.Join(t.TempDir(), "parametron-backup-barrier")
	created, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{
		DataDir: fx.dataDir, BackupDir: backupDir,
		Now: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC),
	})
	close(stop)
	workerWG.Wait()
	if err != nil {
		t.Fatalf("CreateOnline 500 repos: %v", err)
	}
	if ops.Load() <= beforeOps {
		t.Fatalf("worker did not continue check-ins during backup")
	}
	t.Logf("500-repository ref barrier captured with concurrent check-ins in %v (max check-in latency %v)", created.BarrierDuration, time.Duration(maxLatencyNs.Load()))
	if created.BarrierDuration >= time.Second {
		t.Fatalf("barrier with 500 repositories took %v, want under 1s", created.BarrierDuration)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("verify 500-repo backup: %v", err)
	}
}
