package service_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
)

func findAdminProjectRepo(t *testing.T, detail model.AdminProjectDetail, slug string) model.AdminProjectRepository {
	t.Helper()
	for _, repo := range detail.RepositoryList {
		if repo.Slug == slug {
			return repo
		}
	}
	t.Fatalf("repository %s not found in %+v", slug, detail.RepositoryList)
	return model.AdminProjectRepository{}
}

func TestAdminProjectSizesAfterCheckinMergeBranchDeleteAndBackfill(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	askAgain := false
	settings.Defaults.Project.AskAgain = &askAgain
	configureServerLimits(t, fx, settings)

	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "work", Name: "Work"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	repo, err := fx.service.CreateRepository(ctx, fx.user, project.Slug, service.CreateRepositoryInput{Slug: "part-a"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	detail, err := fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if err != nil {
		t.Fatalf("GetAdminProjectDetail empty: %v", err)
	}
	if detail.Approvals != 0 || detail.AskAgain {
		t.Fatalf("approval detail = %+v", detail)
	}
	if emptyRepo := findAdminProjectRepo(t, detail, "part-a"); emptyRepo.SizeBytes != 0 {
		t.Fatalf("empty repository size = %d, want 0", emptyRepo.SizeBytes)
	}
	content := []byte("small content for metrics\n")
	seedRepoFile(t, fx, fx.user, repo.ID, "docs/a.txt", "metrics-seed", content)
	detail, err = fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if err != nil {
		t.Fatalf("detail after seed: %v", err)
	}
	afterSeed := findAdminProjectRepo(t, detail, "part-a")
	if afterSeed.SizeBytes <= int64(len(content)) || afterSeed.LastChangeAt == nil {
		t.Fatalf("after seed repo = %+v", afterSeed)
	}

	// Branch check-in changes Git reachable size and last_change; branch delete
	// recalculates repo size.
	if _, err := fx.service.CreateBranch(ctx, fx.user, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	big := make([]byte, 4096)
	for i := range big {
		big[i] = byte('a' + i%26)
	}
	commitBranchFile(t, fx, fx.user, repo.ID, "feature", "metrics-branch", "docs/big.txt", big, "add")
	detail, _ = fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	withBranch := findAdminProjectRepo(t, detail, "part-a").SizeBytes
	if withBranch <= afterSeed.SizeBytes {
		t.Fatalf("with branch size %d <= after seed %d", withBranch, afterSeed.SizeBytes)
	}
	if _, err := fx.service.DeleteBranch(ctx, fx.user, repo.ID, "feature", apiMeta()); err != nil {
		t.Fatalf("DeleteBranch: %v", err)
	}
	detail, _ = fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	afterBranchDelete := findAdminProjectRepo(t, detail, "part-a")
	if afterBranchDelete.SizeBytes >= withBranch || afterBranchDelete.SizeBytes < afterSeed.SizeBytes {
		t.Fatalf("size after branch delete=%d, want between %d and %d", afterBranchDelete.SizeBytes, afterSeed.SizeBytes, withBranch)
	}

	// Merge updates size and last_change.
	if _, err := fx.service.CreateBranch(ctx, fx.user, repo.ID, service.CreateBranchInput{Name: "merge-me", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch merge-me: %v", err)
	}
	mergeContent := []byte("merged content unique\n")
	commitBranchFile(t, fx, fx.user, repo.ID, "merge-me", "metrics-merge", "docs/merged.txt", mergeContent, "add")
	pr, err := fx.service.CreatePullRequest(ctx, fx.user, repo.ID, service.CreatePullRequestInput{
		Title: "merge metrics", Body: "merge", SourceBranch: "merge-me", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	detail, _ = fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	beforeMerge := findAdminProjectRepo(t, detail, "part-a")
	time.Sleep(time.Millisecond)
	if _, err := fx.service.ReleasePullRequest(ctx, fx.user, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("ReleasePullRequest: %v", err)
	}
	detail, _ = fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	afterMerge := findAdminProjectRepo(t, detail, "part-a")
	if afterMerge.SizeBytes <= 0 || afterMerge.LastChangeAt == nil || beforeMerge.LastChangeAt == nil ||
		*afterMerge.LastChangeAt == *beforeMerge.LastChangeAt {
		t.Fatalf("after merge repo = %+v before=%+v", afterMerge, beforeMerge)
	}

	// Pre-update data: clearing stored metrics and rebuilding Service backfills
	// Git + file storage sizes from the existing Git repository and DB.
	expectedSize := afterMerge.SizeBytes
	if _, err := fx.db.ExecContext(ctx,
		`UPDATE repositories SET size_bytes = 0, size_git_bytes = NULL WHERE id = ?`, repo.ID); err != nil {
		t.Fatalf("clear repository metrics: %v", err)
	}
	reloaded := service.New(fx.store, fx.gitRoot, fx.objects, fx.presigner)
	detail, err = reloaded.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if err != nil {
		t.Fatalf("detail after backfill: %v", err)
	}
	backfilled := findAdminProjectRepo(t, detail, "part-a")
	if backfilled.SizeBytes != expectedSize {
		t.Fatalf("backfilled size = %d, want %d", backfilled.SizeBytes, expectedSize)
	}
	gitSize, err := gitstore.ReachableObjectSize(ctx, gitstore.BarePath(fx.gitRoot, repo.ID))
	if err != nil || gitSize == 0 {
		t.Fatalf("git reachable size = %d err=%v", gitSize, err)
	}
	var storedGit int64
	if err := fx.db.QueryRowContext(ctx, `SELECT size_git_bytes FROM repositories WHERE id = ?`, repo.ID).Scan(&storedGit); err != nil || storedGit != gitSize {
		t.Fatalf("stored git bytes = %d want %d err=%v", storedGit, gitSize, err)
	}

	// Repository deletion removes its contribution from project storage counts.
	repoB, err := fx.service.CreateRepository(ctx, fx.user, project.Slug, service.CreateRepositoryInput{Slug: "part-b"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository part-b: %v", err)
	}
	contentB := []byte("part b unique content\n")
	seedRepoFile(t, fx, fx.user, repoB.ID, "docs/b.txt", "metrics-b-seed", contentB)
	beforeDelete, _ := fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if beforeDelete.Repositories != 2 || beforeDelete.StorageUsedBytes < int64(len(contentB)) {
		t.Fatalf("before repo delete detail = %+v", beforeDelete)
	}
	if _, err := fx.service.DeleteRepository(ctx, fx.user, project.Slug, "part-b",
		service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); err != nil {
		t.Fatalf("DeleteRepository: %v", err)
	}
	afterDelete, _ := fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if afterDelete.Repositories != 1 || afterDelete.StorageUsedBytes >= beforeDelete.StorageUsedBytes ||
		beforeDelete.StorageUsedBytes-afterDelete.StorageUsedBytes < int64(len(contentB)) {
		t.Fatalf("after repo delete detail = %+v before=%+v", afterDelete, beforeDelete)
	}
}

func TestAdminProjectOwnerChangeAndDeactivationConcurrentNeverHalf(t *testing.T) {
	for iteration := 0; iteration < 1; iteration++ {
		fx := newFixture(t)
		ctx := context.Background()
		settings := serverconfig.BuiltinSettings()
		settings.Defaults.Project.Approvals = 0
		configureServerLimits(t, fx, settings)
		falseValue := false
		target, err := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{
			Username: "target", Email: "target@example.test", Password: "TargetPass1!",
			Role: strPtr("member"), MustChangePassword: &falseValue,
		}, apiMeta())
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "work", Name: "Work"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var patchErr error
		var disabled model.User
		var disableErr error
		newName := "Renamed"
		go func() {
			defer wg.Done()
			<-start
			_, patchErr = fx.service.AdminUpdateProject(ctx, fx.user, project.Slug, service.AdminUpdateProjectInput{
				Name: &newName, OwnerID: &target.ID,
			}, apiMeta())
		}()
		go func() {
			defer wg.Done()
			<-start
			disabled, disableErr = fx.service.SetUserDisabledWithReleaseLocks(ctx, fx.user, target.ID, true, false, apiMeta())
		}()
		close(start)
		wg.Wait()
		if disableErr != nil || !disabled.Disabled {
			t.Fatalf("iteration %d disable result=%+v err=%v", iteration, disabled, disableErr)
		}
		detail, err := fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
		if err != nil {
			t.Fatalf("iteration %d detail: %v", iteration, err)
		}
		if patchErr == nil {
			if detail.Owner.ID != target.ID || detail.Name != "Renamed" || !detail.Owner.Disabled {
				t.Fatalf("iteration %d successful patch final state = %+v", iteration, detail)
			}
		} else {
			if model.Code(patchErr) != "user_disabled" {
				t.Fatalf("iteration %d patch error code=%q err=%v", iteration, model.Code(patchErr), patchErr)
			}
			if detail.Owner.ID != fx.user.ID || detail.Name != "Work" {
				t.Fatalf("iteration %d failed patch left partial state = %+v", iteration, detail)
			}
		}
	}
}

func TestAdminReleaseLocksAndCheckinConcurrentNeverHalf(t *testing.T) {
	for iteration := 0; iteration < 1; iteration++ {
		fx := newFixture(t)
		ctx := context.Background()
		settings := serverconfig.BuiltinSettings()
		settings.Defaults.Project.Approvals = 0
		configureServerLimits(t, fx, settings)
		falseValue := false
		target, err := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{
			Username: "worker", Email: "worker@example.test", Password: "WorkerPass1!",
			Role: strPtr("member"), MustChangePassword: &falseValue,
		}, apiMeta())
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "work", Name: "Work"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		repo, err := fx.service.CreateRepository(ctx, fx.user, project.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateRepository: %v", err)
		}
		seedRepoFile(t, fx, fx.user, repo.ID, "docs/base.txt", "race-base", []byte("base\n"))
		if _, err := fx.service.ReplaceTeamMembers(ctx, fx.user, project.Slug, "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{target.ID}}, apiMeta()); err != nil {
			t.Fatalf("ReplaceTeamMembers: %v", err)
		}
		checkout := mustCheckout(t, fx, target, repo.ID, "docs/race.txt")
		content := []byte("race content\n")
		digest := uploadObject(t, fx, content)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var checkinResult service.CheckinResult
		var checkinErr error
		var releaseErr error
		go func() {
			defer wg.Done()
			<-start
			checkinResult, checkinErr = fx.service.Checkin(ctx, target, repo.ID, service.CheckinInput{
				BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: "release-race",
				Changes: []model.CheckinChange{{Path: "docs/race.txt", Action: "add", SHA256: digest}},
			}, apiMeta())
		}()
		go func() {
			defer wg.Done()
			<-start
			releaseErr = fx.service.AdminReleaseRepositoryLocks(ctx, fx.user, project.Slug, "part-x",
				service.AdminReleaseRepositoryLocksInput{UserID: target.ID}, apiMeta())
		}()
		close(start)
		wg.Wait()
		if releaseErr != nil {
			t.Fatalf("iteration %d release error: %v", iteration, releaseErr)
		}
		var locks, prepared int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE owner_id = ? AND repo_id = ?`, target.ID, repo.ID).Scan(&locks); err != nil || locks != 0 {
			t.Fatalf("iteration %d locks=%d err=%v", iteration, locks, err)
		}
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE repo_id = ? AND status = 'prepared'`, repo.ID).Scan(&prepared); err != nil || prepared != 0 {
			t.Fatalf("iteration %d prepared intents=%d err=%v", iteration, prepared, err)
		}
		head, _, _ := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "main")
		if checkinErr == nil {
			if checkinResult.CommitSHA == "" || head != checkinResult.CommitSHA {
				t.Fatalf("iteration %d successful checkin commit=%q head=%q", iteration, checkinResult.CommitSHA, head)
			}
			var status string
			if err := fx.db.QueryRowContext(ctx, `SELECT status FROM checkin_intents WHERE idempotency_key = 'release-race'`).Scan(&status); err != nil || status != "committed" {
				t.Fatalf("iteration %d intent status=%q err=%v", iteration, status, err)
			}
		} else {
			if model.Code(checkinErr) != "lock_not_held" {
				t.Fatalf("iteration %d checkin code=%q err=%v", iteration, model.Code(checkinErr), checkinErr)
			}
			var intents int
			if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE idempotency_key = 'release-race'`).Scan(&intents); err != nil || intents != 0 {
				t.Fatalf("iteration %d failed checkin left %d intents err=%v", iteration, intents, err)
			}
		}
	}
}
