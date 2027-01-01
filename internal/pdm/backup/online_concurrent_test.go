package backup_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/httpapi"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/objstore/s3test"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

type concurrentBackupFixture struct {
	dataDir  string
	gitRoot  string
	db       *storage.DB
	svc      *service.Service
	objects  objstore.Store
	owner    model.User
	project  model.Project
	other    model.Project
	repo     model.Repository
	issue    model.WorkItem
	s3Server *s3test.Server
}

func putContentObject(t *testing.T, ctx context.Context, objects objstore.Store, content []byte) string {
	t.Helper()
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	if _, err := objects.Put(ctx, digest, bytes.NewReader(content)); err != nil {
		t.Fatalf("put object: %v", err)
	}
	return digest
}

func newConcurrentBackupFixture(t *testing.T, useS3 bool) *concurrentBackupFixture {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	presignKey, err := objstore.LoadOrCreateKey(filepath.Join(dataDir, "presign.key"))
	if err != nil {
		t.Fatalf("presign key: %v", err)
	}
	notificationKey, err := objstore.LoadOrCreateKey(filepath.Join(dataDir, "notification.key"))
	if err != nil {
		t.Fatalf("notification key: %v", err)
	}
	db, err := storage.Open(filepath.Join(dataDir, "pdm.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	st := store.New(db)
	owner, err := st.EnsureBootstrapUser(ctx, "admin", "admin@parametron.local")
	if err != nil {
		t.Fatalf("bootstrap user: %v", err)
	}
	gitRoot := filepath.Join(dataDir, "git")
	var objects objstore.Store
	var s3Server *s3test.Server
	if useS3 {
		s3Server = s3test.New()
		t.Cleanup(s3Server.Close)
		objects = newS3TestBackupStore(t, s3Server)
	} else {
		objects = objstore.NewLocal(filepath.Join(dataDir, "objects"))
	}
	svc := service.NewWithNotificationKey(st, gitRoot, objects,
		objstore.NewPresigner(presignKey, objstore.DefaultPresignTTL), notificationKey)
	quiet := newDiscardLogger()
	manager := serverconfig.Load(ctx, dataDir, quiet)
	svc.ConfigureServerSettings(manager)
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	askAgain := false
	settings.Defaults.Project.AskAgain = &askAgain
	if err := svc.SaveServerSettings(ctx, owner, settings, nil); err != nil {
		t.Fatalf("SaveServerSettings: %v", err)
	}
	project, err := svc.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "work", Name: "Work"}, backupMeta())
	if err != nil {
		t.Fatalf("CreateProject work: %v", err)
	}
	repo, err := svc.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "main"}, backupMeta())
	if err != nil {
		t.Fatalf("CreateRepository main: %v", err)
	}
	seedDigest := putContentObject(t, ctx, objects, []byte("seed-content\n"))
	checkout, err := svc.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Paths: []string{"seed.txt"}}, backupMeta())
	if err != nil {
		t.Fatalf("seed Checkout: %v", err)
	}
	if _, err := svc.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		IdempotencyKey: "seed", BaseCommitSHA: checkout.BaseCommitSHA,
		Changes: []model.CheckinChange{{Path: "seed.txt", Action: "add", SHA256: seedDigest}},
	}, backupMeta()); err != nil {
		t.Fatalf("seed Checkin: %v", err)
	}
	_, _ = svc.ReleaseLockGroup(ctx, owner, repo.ID, checkout.LockGroupID, backupMeta())
	other, err := svc.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "target", Name: "Target"}, backupMeta())
	if err != nil {
		t.Fatalf("CreateProject target: %v", err)
	}
	issue, err := svc.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "backup race issue", Body: "body",
	}, backupMeta())
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	return &concurrentBackupFixture{
		dataDir: dataDir, gitRoot: gitRoot, db: db, svc: svc, objects: objects,
		owner: owner, project: project, other: other, repo: repo, issue: issue, s3Server: s3Server,
	}
}

func newDiscardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func runConcurrentOperations(
	ctx context.Context,
	t *testing.T,
	fx *concurrentBackupFixture,
	stop <-chan struct{},
) (wait func() error) {
	t.Helper()
	errCh := make(chan error, 64)
	var wg sync.WaitGroup
	report := func(err error) {
		if err == nil {
			return
		}
		select {
		case errCh <- err:
		default:
		}
	}
	// Service operations: checkin, merge, upload, attach/remove, branches, repo copy/delete.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for cycle := 0; ; cycle++ {
			select {
			case <-stop:
				return
			default:
			}
			cycleCtx := context.Background()
			branch := fmt.Sprintf("race-%d", cycle)
			if _, err := fx.svc.CreateBranch(cycleCtx, fx.owner, fx.repo.ID, service.CreateBranchInput{Name: branch, StartPoint: "main"}, backupMeta()); err != nil {
				report(fmt.Errorf("create branch %s: %w", branch, err))
				return
			}
			content := []byte(fmt.Sprintf("race checkin content %d\n", cycle))
			sum := sha256.Sum256(content)
			digest := hex.EncodeToString(sum[:])
			if _, err := fx.objects.Put(cycleCtx, digest, bytes.NewReader(content)); err != nil {
				report(fmt.Errorf("upload checkin object %d: %w", cycle, err))
				return
			}
			path := fmt.Sprintf("docs/race-%d.txt", cycle)
			checkout, err := fx.svc.Checkout(cycleCtx, fx.owner, fx.repo.ID, service.CheckoutInput{Branch: branch, Paths: []string{path}}, backupMeta())
			if err != nil {
				report(fmt.Errorf("checkout %s: %w", branch, err))
				return
			}
			if _, err := fx.svc.Checkin(cycleCtx, fx.owner, fx.repo.ID, service.CheckinInput{
				Branch: branch, IdempotencyKey: fmt.Sprintf("race-checkin-%d", cycle), BaseCommitSHA: checkout.BaseCommitSHA,
				Changes: []model.CheckinChange{{Path: path, Action: "add", SHA256: digest}},
			}, backupMeta()); err != nil {
				report(fmt.Errorf("checkin %s: %w", branch, err))
				return
			}
			_, _ = fx.svc.ReleaseLockGroup(cycleCtx, fx.owner, fx.repo.ID, checkout.LockGroupID, backupMeta())
			if cycle%2 == 0 {
				pr, err := fx.svc.CreatePullRequest(cycleCtx, fx.owner, fx.repo.ID, service.CreatePullRequestInput{
					Title: fmt.Sprintf("race pr %d", cycle), Body: "race", SourceBranch: branch, TargetBranch: "main",
				}, backupMeta())
				if err != nil {
					report(fmt.Errorf("create pull request %s: %w", branch, err))
					return
				}
				if _, err := fx.svc.ReleasePullRequest(cycleCtx, fx.owner, fx.repo.ID, pr.Number, service.ReleasePullRequestInput{}, backupMeta()); err != nil {
					report(fmt.Errorf("merge pull request %s: %w", branch, err))
					return
				}
			} else {
				if _, err := fx.svc.DeleteBranch(cycleCtx, fx.owner, fx.repo.ID, branch, backupMeta()); err != nil && model.Code(err) != "branch_not_found" {
					report(fmt.Errorf("delete branch %s: %w", branch, err))
					return
				}
			}
			attContent := []byte(fmt.Sprintf("attachment content %d\n", cycle))
			attSum := sha256.Sum256(attContent)
			attDigest := hex.EncodeToString(attSum[:])
			if _, err := fx.objects.Put(cycleCtx, attDigest, bytes.NewReader(attContent)); err != nil {
				report(fmt.Errorf("upload attachment object %d: %w", cycle, err))
				return
			}
			attachment, err := fx.svc.CreateWorkItemAttachment(cycleCtx, fx.owner, fx.repo.ID, fx.issue.Number, service.AddWorkItemAttachmentInput{
				Path: fmt.Sprintf("attachments/race-%d.txt", cycle), ContentType: "text/plain; charset=utf-8",
				SHA256: attDigest, SizeBytes: int64(len(attContent)),
			}, backupMeta())
			if err != nil {
				report(fmt.Errorf("add attachment %d: %w", cycle, err))
				return
			}
			if _, err := fx.svc.DeleteWorkItemAttachment(cycleCtx, fx.owner, fx.repo.ID, fx.issue.Number, attachment.ID, backupMeta()); err != nil {
				report(fmt.Errorf("remove attachment %d: %w", cycle, err))
				return
			}
			if cycle%3 == 0 {
				slug := fmt.Sprintf("copy-%d", cycle)
				forked, err := fx.svc.ForkRepository(cycleCtx, fx.owner, fx.repo.ID, service.ForkRepositoryInput{
					Project: fx.other.Slug, Slug: slug,
				}, backupMeta())
				if err != nil {
					report(fmt.Errorf("fork copy %d: %w", cycle, err))
					return
				}
				if _, err := fx.svc.DeleteRepository(cycleCtx, fx.owner, fx.other.Slug, forked.Slug,
					service.LifecycleDeleteInput{Confirm: true, Force: true}, backupMeta()); err != nil {
					report(fmt.Errorf("delete copied repo %d: %w", cycle, err))
					return
				}
			}
		}
	}()
	// Unreferenced uploads continue too; an unfinished/extra upload must not fail backups.
	var uploadCount atomic.Int64
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			content := []byte(fmt.Sprintf("unreferenced upload %d\n", i))
			sum := sha256.Sum256(content)
			digest := hex.EncodeToString(sum[:])
			if _, err := fx.objects.Put(ctx, digest, bytes.NewReader(content)); err != nil {
				report(fmt.Errorf("upload %d: %w", i, err))
				return
			}
			uploadCount.Add(1)
		}
	}()
	return func() error {
		wg.Wait()
		select {
		case err := <-errCh:
			return err
		default:
			return nil
		}
	}
}

func verifyRestoredServer(t *testing.T, restoreDir string, objects objstore.Store) {
	t.Helper()
	ctx := context.Background()
	db, err := storage.Open(filepath.Join(restoreDir, "pdm.db"))
	if err != nil {
		t.Fatalf("restored storage.Open: %v", err)
	}
	defer db.Close()
	st := store.New(db)
	owner, err := st.GetUserByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("restored owner: %v", err)
	}
	notificationKey, err := os.ReadFile(filepath.Join(restoreDir, "notification.key"))
	if err != nil {
		t.Fatalf("restored notification key: %v", err)
	}
	presignKey, err := objstore.LoadOrCreateKey(filepath.Join(restoreDir, "presign.key"))
	if err != nil {
		t.Fatalf("restored presign key: %v", err)
	}
	gitRoot := filepath.Join(restoreDir, "git")
	svc := service.NewWithNotificationKey(st, gitRoot, objects,
		objstore.NewPresigner(presignKey, objstore.DefaultPresignTTL), notificationKey)
	manager := serverconfig.Load(ctx, restoreDir, newDiscardLogger())
	svc.ConfigureServerSettings(manager)
	if _, err := svc.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC(), IntentStaleAfter: 0, OrphanGrace: 0,
	}); err != nil {
		t.Fatalf("restored RunRecovery: %v", err)
	}
	var preparedCheckins, preparedMerges int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE status = 'prepared'`).Scan(&preparedCheckins); err != nil {
		t.Fatalf("query prepared checkins: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM merge_intents WHERE status = 'prepared'`).Scan(&preparedMerges); err != nil {
		t.Fatalf("query prepared merges: %v", err)
	}
	if preparedCheckins != 0 || preparedMerges != 0 {
		t.Fatalf("recovery left open intents: checkins=%d merges=%d", preparedCheckins, preparedMerges)
	}
	handler := httpapi.NewHandler(httpapi.Config{
		DB: db, Service: svc, Logger: newDiscardLogger(),
		TokenAuthenticator: func(token string) (model.User, bool) {
			if token == "restored-token" {
				return owner, true
			}
			return model.User{}, false
		},
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	request := func(path string) (*http.Response, []byte) {
		req, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatalf("new request %s: %v", path, err)
		}
		req.Header.Set("Authorization", "Bearer restored-token")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, body
	}
	if resp, body := request("/readyz"); resp.StatusCode != http.StatusOK {
		t.Fatalf("restored /readyz status=%d body=%s", resp.StatusCode, body)
	}
	if resp, body := request("/api/v1/projects"); resp.StatusCode != http.StatusOK {
		t.Fatalf("restored /projects status=%d body=%s", resp.StatusCode, body)
	}
	rows, err := db.QueryContext(ctx, `SELECT id FROM repositories WHERE deleted_at IS NULL ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("list restored repositories: %v", err)
	}
	var repoIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan restored repository: %v", err)
		}
		repoIDs = append(repoIDs, id)
	}
	rows.Close()
	if len(repoIDs) == 0 {
		t.Fatal("restored server has no active repositories")
	}
	for _, repoID := range repoIDs {
		resp, body := request(fmt.Sprintf("/api/v1/repos/%d/branches", repoID))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("restored branches repo %d status=%d body=%s", repoID, resp.StatusCode, body)
		}
		var branchList service.BranchListResult
		if err := json.Unmarshal(body, &branchList); err != nil {
			t.Fatalf("decode restored branches: %v body=%s", err, body)
		}
		repoDir := gitstore.BarePath(gitRoot, repoID)
		for _, branch := range branchList.Branches {
			if branch.HeadCommitSHA == "" {
				continue
			}
			files, err := gitstore.ListTreeFiles(ctx, repoDir, branch.HeadCommitSHA)
			if err != nil {
				t.Fatalf("restored list tree repo %d branch %s: %v", repoID, branch.Name, err)
			}
			for _, file := range files {
				segments := strings.Split(file.Path, "/")
				for i := range segments {
					segments[i] = url.PathEscape(segments[i])
				}
				filePath := fmt.Sprintf("/api/v1/repos/%d/files/%s?branch=%s", repoID, strings.Join(segments, "/"), url.QueryEscape(branch.Name))
				resp, body := request(filePath)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("restored file %s repo %d branch %s status=%d body=%s", file.Path, repoID, branch.Name, resp.StatusCode, body)
				}
				var meta model.RepoFileMetadata
				if err := json.Unmarshal(body, &meta); err != nil || meta.SHA256 != file.SHA256 {
					t.Fatalf("restored file metadata path=%s meta=%+v err=%v want sha=%s", file.Path, meta, err, file.SHA256)
				}
				reader, err := objects.Open(ctx, file.SHA256)
				if err != nil {
					t.Fatalf("restored object open %s: %v", file.SHA256, err)
				}
				sum := sha256.New()
				written, copyErr := io.Copy(sum, reader)
				reader.Close()
				if copyErr != nil || written != file.SizeBytes || hex.EncodeToString(sum.Sum(nil)) != file.SHA256 {
					t.Fatalf("restored object read %s written=%d want=%d err=%v", file.SHA256, written, file.SizeBytes, copyErr)
				}
			}
		}
	}
	// Every object row the database knows must be readable in the restored store.
	objectQueries := []string{
		`SELECT DISTINCT sha256 FROM lfs_objects`,
		`SELECT DISTINCT sha256 FROM artifacts`,
		`SELECT DISTINCT manifest_sha256 FROM record_packages`,
		`SELECT DISTINCT payload_sha256 FROM normalized_records`,
		`SELECT DISTINCT sha256 FROM record_package_raw_evidence`,
		`SELECT DISTINCT sha256 FROM record_package_artifact_files`,
		`SELECT DISTINCT sha256 FROM work_item_attachments`,
	}
	for _, query := range objectQueries {
		objRows, err := db.QueryContext(ctx, query)
		if err != nil {
			t.Fatalf("query restored object refs: %v", err)
		}
		for objRows.Next() {
			var sha string
			if err := objRows.Scan(&sha); err != nil {
				objRows.Close()
				t.Fatalf("scan restored object ref: %v", err)
			}
			reader, err := objects.Open(ctx, sha)
			if err != nil {
				objRows.Close()
				t.Fatalf("restored db object %s missing: %v", sha, err)
			}
			_, _ = io.Copy(io.Discard, reader)
			reader.Close()
		}
		objRows.Close()
	}
}

func TestOnlineBackupsWhileWorkersRunRestoreAndStartServer(t *testing.T) {
	for _, useS3 := range []bool{false, true} {
		name := "local"
		if useS3 {
			name = "s3"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			fx := newConcurrentBackupFixture(t, useS3)
			stop := make(chan struct{})
			waitWorkers := runConcurrentOperations(ctx, t, fx, stop)
			// Ensure worker/upload operations overlap the first backup.
			time.Sleep(80 * time.Millisecond)
			backupCount := 3
			if useS3 {
				backupCount = 2
			}
			root := t.TempDir()
			for i := 0; i < backupCount; i++ {
				backupDir := filepath.Join(root, fmt.Sprintf("parametron-backup-%02d", i))
				created, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{
					DataDir: fx.dataDir, BackupDir: backupDir,
					Objects: fx.objects,
					Now:     time.Date(2027, 1, 1, 12, i, 0, 0, time.UTC),
				})
				if err != nil {
					close(stop)
					_ = waitWorkers()
					t.Fatalf("backup %d CreateOnline: %v", i, err)
				}
				if created.BarrierDuration >= time.Second {
					t.Fatalf("backup %d barrier took %v", i, created.BarrierDuration)
				}
				if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
					close(stop)
					_ = waitWorkers()
					t.Fatalf("backup %d Verify: %v", i, err)
				}
				restoreDir := filepath.Join(t.TempDir(), "restored")
				restoreOpts := backup.RestoreOptions{BackupDir: backupDir, DataDir: restoreDir}
				restoredObjects := objstore.Store(objstore.NewLocal(filepath.Join(restoreDir, "objects")))
				if useS3 {
					targetFake := s3test.New()
					targetStore := newS3TestBackupStore(t, targetFake)
					restoredObjects = targetStore
					restoreOpts.ObjectStore = func(string) objstore.Store { return targetStore }
					defer targetFake.Close()
				}
				if _, err := backup.Restore(ctx, restoreOpts); err != nil {
					close(stop)
					_ = waitWorkers()
					t.Fatalf("backup %d Restore: %v", i, err)
				}
				verifyRestoredServer(t, restoreDir, restoredObjects)
			}
			close(stop)
			if err := waitWorkers(); err != nil {
				t.Fatalf("worker operation failed: %v", err)
			}
		})
	}
}
