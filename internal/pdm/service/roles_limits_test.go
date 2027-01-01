package service_test

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
)

func configureServerLimits(t *testing.T, fx fixture, settings serverconfig.Settings) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 100}))
	manager := serverconfig.Load(context.Background(), t.TempDir(), logger)
	fx.service.ConfigureServerSettings(manager)
	if err := fx.service.SaveServerSettings(context.Background(), fx.user, settings, nil); err != nil {
		t.Fatalf("SaveServerSettings: %v", err)
	}
}

func limitPtr(value int64) serverconfig.Limit {
	return serverconfig.Limit{Set: true, Value: &value}
}

func TestServerDefaultLimitsApplyToNewProjectsAndUsersOnly(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	configureServerLimits(t, fx, serverconfig.Settings{
		Defaults: serverconfig.Defaults{
			Project: serverconfig.ProjectDefaults{
				Approvals:       1,
				StorageLimitGB:  limitPtr(1),
				MaxRepositories: limitPtr(2),
			},
			User: serverconfig.UserDefaults{
				Role:        model.RoleManager,
				MaxProjects: limitPtr(2),
			},
		},
	})
	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "first", Name: "First"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject first: %v", err)
	}
	if project.StorageQuotaBytes == nil || *project.StorageQuotaBytes != serverconfig.BytesPerGB {
		t.Fatalf("default project quota = %v, want 1 GiB", project.StorageQuotaBytes)
	}
	if project.MaxRepositories == nil || *project.MaxRepositories != 2 {
		t.Fatalf("default project max repositories = %v, want 2", project.MaxRepositories)
	}
	user, err := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{
		Username: "newuser", Email: "newuser@example.test", Password: "password-123",
	}, apiMeta())
	if err != nil || user.Role != model.RoleManager || user.IsInstanceAdmin {
		t.Fatalf("default user = %+v err=%v", user, err)
	}

	configureServerLimits(t, fx, serverconfig.Settings{
		Defaults: serverconfig.Defaults{
			Project: serverconfig.ProjectDefaults{
				Approvals:       1,
				StorageLimitGB:  serverconfig.Limit{Set: true},
				MaxRepositories: serverconfig.Limit{Set: true},
			},
			User: serverconfig.UserDefaults{
				Role:        model.RoleMember,
				MaxProjects: serverconfig.Limit{Set: true},
			},
		},
	})
	unchanged, err := fx.service.GetProject(ctx, fx.user, "first")
	if err != nil {
		t.Fatalf("GetProject first: %v", err)
	}
	if unchanged.StorageQuotaBytes == nil || *unchanged.StorageQuotaBytes != serverconfig.BytesPerGB ||
		unchanged.MaxRepositories == nil || *unchanged.MaxRepositories != 2 {
		t.Fatalf("existing project changed after defaults update: %+v", unchanged)
	}
	second, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "second", Name: "Second"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject second: %v", err)
	}
	if second.StorageQuotaBytes != nil || second.MaxRepositories != nil {
		t.Fatalf("new unlimited project = %+v", second)
	}
	member, err := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{
		Username: "member", Email: "member@example.test", Password: "password-123",
	}, apiMeta())
	if err != nil || member.Role != model.RoleMember {
		t.Fatalf("member default = %+v err=%v", member, err)
	}
	existing, err := fx.service.GetUser(ctx, fx.user, user.ID)
	if err != nil || existing.Role != model.RoleManager {
		t.Fatalf("existing user role changed = %+v err=%v", existing, err)
	}
}

func TestRepositoryLimitCountsForksAndArchivedButNotDeletedOrConfig(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	configureServerLimits(t, fx, serverconfig.Settings{
		Defaults: serverconfig.Defaults{
			Project: serverconfig.ProjectDefaults{
				Approvals:       1,
				StorageLimitGB:  serverconfig.Limit{Set: true},
				MaxRepositories: limitPtr(1),
			},
		},
	})
	sourceProject, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "source", Name: "Source"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject source: %v", err)
	}
	sourceRepo, err := fx.service.CreateRepository(ctx, fx.user, sourceProject.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository source: %v", err)
	}
	_ = seedRepoFile(t, fx, fx.user, sourceRepo.ID, "docs/a.txt", "repo-limit-seed", []byte("base\n"))

	target, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "target", Name: "Target"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject target: %v", err)
	}
	targetRepo, err := fx.service.CreateRepository(ctx, fx.user, target.Slug, service.CreateRepositoryInput{Slug: "first"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository target first (config repo must not count): %v", err)
	}
	if _, err := fx.service.CreateRepository(ctx, fx.user, target.Slug, service.CreateRepositoryInput{Slug: "second"}, apiMeta()); model.Code(err) != "repository_limit_reached" {
		t.Fatalf("second repository code = %q err=%v", model.Code(err), err)
	}
	if _, err := fx.service.ArchiveRepository(ctx, fx.user, target.Slug, targetRepo.Slug, apiMeta()); err != nil {
		t.Fatalf("ArchiveRepository: %v", err)
	}
	if _, err := fx.service.ForkRepository(ctx, fx.user, sourceRepo.ID, service.ForkRepositoryInput{Project: target.Slug, Slug: "forked"}, apiMeta()); model.Code(err) != "repository_limit_reached" {
		t.Fatalf("fork at limit (archived counts) code = %q err=%v", model.Code(err), err)
	}
	if _, err := fx.service.DeleteRepository(ctx, fx.user, target.Slug, targetRepo.Slug, service.LifecycleDeleteInput{Confirm: true}, apiMeta()); err != nil {
		t.Fatalf("DeleteRepository first: %v", err)
	}
	forked, err := fx.service.ForkRepository(ctx, fx.user, sourceRepo.ID, service.ForkRepositoryInput{Project: target.Slug, Slug: "forked"}, apiMeta())
	if err != nil {
		t.Fatalf("fork after delete: %v", err)
	}
	if forked.ProjectID != target.ID {
		t.Fatalf("forked project = %d, want %d", forked.ProjectID, target.ID)
	}
	if _, err := fx.service.CreateRepository(ctx, fx.user, target.Slug, service.CreateRepositoryInput{Slug: "third"}, apiMeta()); model.Code(err) != "repository_limit_reached" {
		t.Fatalf("creation after fork (forks count) code = %q err=%v", model.Code(err), err)
	}
}
