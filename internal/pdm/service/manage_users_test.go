package service_test

import (
	"context"
	"sync"
	"testing"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
)

func TestDisableWithReleaseLocksAndConcurrentCheckinNeverHalf(t *testing.T) {
	for iteration := 0; iteration < 2; iteration++ {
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
		_ = seedRepoFile(t, fx, fx.user, repo.ID, "docs/base.txt", "race-base", []byte("base\n"))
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
		var disabledUser model.User
		var disableErr error
		go func() {
			defer wg.Done()
			<-start
			checkinResult, checkinErr = fx.service.Checkin(ctx, target, repo.ID, service.CheckinInput{
				BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: "race-checkin",
				Changes: []model.CheckinChange{{Path: "docs/race.txt", Action: "add", SHA256: digest}},
			}, apiMeta())
		}()
		go func() {
			defer wg.Done()
			<-start
			disabledUser, disableErr = fx.service.SetUserDisabledWithReleaseLocks(ctx, fx.user, target.ID, true, true, apiMeta())
		}()
		close(start)
		wg.Wait()
		if disableErr != nil || !disabledUser.Disabled {
			t.Fatalf("iteration %d disable result=%+v err=%v", iteration, disabledUser, disableErr)
		}
		var locks int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE owner_id = ?`, target.ID).Scan(&locks); err != nil || locks != 0 {
			t.Fatalf("iteration %d locks=%d err=%v, want 0", iteration, locks, err)
		}
		var prepared int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE repo_id = ? AND status = 'prepared'`, repo.ID).Scan(&prepared); err != nil || prepared != 0 {
			t.Fatalf("iteration %d prepared intents=%d err=%v", iteration, prepared, err)
		}
		head, _, _ := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "main")
		if checkinErr == nil {
			if checkinResult.CommitSHA == "" || head != checkinResult.CommitSHA {
				t.Fatalf("iteration %d successful checkin commit=%q head=%q", iteration, checkinResult.CommitSHA, head)
			}
			var status string
			if err := fx.db.QueryRowContext(ctx, `SELECT status FROM checkin_intents WHERE idempotency_key = 'race-checkin'`).Scan(&status); err != nil || status != "committed" {
				t.Fatalf("iteration %d intent status=%q err=%v", iteration, status, err)
			}
		} else {
			if model.Code(checkinErr) != "lock_not_held" {
				t.Fatalf("iteration %d checkin error code=%q err=%v", iteration, model.Code(checkinErr), checkinErr)
			}
			var intentCount int
			if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE idempotency_key = 'race-checkin'`).Scan(&intentCount); err != nil || intentCount != 0 {
				t.Fatalf("iteration %d failed checkin left intent count=%d err=%v", iteration, intentCount, err)
			}
		}
	}
}
