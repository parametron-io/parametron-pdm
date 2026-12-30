package service_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func TestNewProjectUsesServerApprovalsAndExistingProjectsUnchanged(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := storage.Open(filepath.Join(dataDir, "pdm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	st := store.New(db)
	owner, err := st.EnsureBootstrapUser(ctx, "admin", "admin@parametron.local")
	if err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	objects := objstore.NewLocal(filepath.Join(dataDir, "objects"))
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	svc := service.New(st, filepath.Join(dataDir, "git"), objects, presigner)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 100}))
	manager := serverconfig.Load(ctx, dataDir, logger)
	svc.ConfigureServerSettings(manager)

	save := func(approvals int) {
		t.Helper()
		err := svc.SaveServerSettings(ctx, owner, serverconfig.Settings{
			Defaults: serverconfig.Defaults{Project: serverconfig.ProjectDefaults{Approvals: approvals}},
		}, nil)
		if err != nil {
			t.Fatalf("SaveServerSettings(%d): %v", approvals, err)
		}
	}
	compiledApproval := func(project model.Project) int {
		t.Helper()
		compiled, err := st.GetCompiledPolicy(ctx, project.ID)
		if err != nil {
			t.Fatalf("GetCompiledPolicy: %v", err)
		}
		var decoded policypkg.CompiledPolicy
		if err := json.Unmarshal(compiled.PolicyBlob, &decoded); err != nil {
			t.Fatalf("decode compiled policy: %v", err)
		}
		if decoded.Workflows.Approval == nil || decoded.Workflows.Approval.Needed == nil {
			t.Fatalf("missing approval policy: %+v", decoded.Workflows.Approval)
		}
		return *decoded.Workflows.Approval.Needed
	}

	save(0)
	projectZero, err := svc.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "zero", Name: "Zero"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject zero: %v", err)
	}
	if got := compiledApproval(projectZero); got != 0 {
		t.Fatalf("zero project approval needed = %d, want 0", got)
	}
	headOf := func(project model.Project) string {
		t.Helper()
		head, exists, err := gitstore.Head(ctx, gitstore.BarePath(filepath.Join(dataDir, "git"), project.ConfigRepoID), "main")
		if err != nil || !exists {
			t.Fatalf("Head: %q exists=%v err=%v", head, exists, err)
		}
		return head
	}
	headZeroBefore := headOf(projectZero)

	save(2)
	if got := compiledApproval(projectZero); got != 0 {
		t.Fatalf("existing project approval changed to %d", got)
	}
	if got := headOf(projectZero); got != headZeroBefore {
		t.Fatalf("existing project config commit changed: %s -> %s", headZeroBefore, got)
	}
	projectTwo, err := svc.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "two", Name: "Two"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject two: %v", err)
	}
	if got := compiledApproval(projectTwo); got != 2 {
		t.Fatalf("two project approval needed = %d, want 2", got)
	}
	if err := svc.SaveServerSettings(ctx, owner, serverconfig.Settings{
		Company:  &serverconfig.Company{Name: "Acme", TimeZone: "Europe/Istanbul"},
		Defaults: serverconfig.Defaults{Project: serverconfig.ProjectDefaults{Approvals: 1}},
	}, nil); err != nil {
		t.Fatalf("SaveServerSettings company: %v", err)
	}
	projectDefault, err := svc.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "default", Name: "Default"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject default: %v", err)
	}
	if got := compiledApproval(projectDefault); got != 1 {
		t.Fatalf("default project approval needed = %d, want 1", got)
	}
}
