package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
)

func serverSettingsWith(defaultsMod func(*serverconfig.Settings)) serverconfig.Settings {
	settings := serverconfig.BuiltinSettings()
	defaultsMod(&settings)
	return settings
}

func TestAdminSettingsCommitAndAuditSurviveCanceledContext(t *testing.T) {
	fx := newFixture(t)
	configureServerLimits(t, fx, serverconfig.BuiltinSettings())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	settings := serverconfig.BuiltinSettings()
	settings.Company = &serverconfig.Company{Name: "Acme", TimeZone: "UTC"}
	settings.Defaults.Project.Approvals = 2
	view, err := fx.service.UpdateAdminSettings(ctx, fx.user, fx.service.ServerSettingsSnapshot().Revision, settings, apiMeta())
	if err != nil {
		t.Fatalf("UpdateAdminSettings with canceled context: %v", err)
	}
	if view.Revision == nil || view.Settings.Company == nil || view.Settings.Defaults.Project.Approvals != 2 {
		t.Fatalf("UpdateAdminSettings view = %+v", view)
	}
	var auditActor int64
	var auditCount int
	if err := fx.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM audit_events WHERE action = 'server.settings_updated'`,
	).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("audit count = %d err=%v, want 1", auditCount, err)
	}
	if err := fx.db.QueryRowContext(context.Background(),
		`SELECT actor_id FROM audit_events WHERE action = 'server.settings_updated'`,
	).Scan(&auditActor); err != nil || auditActor != fx.user.ID {
		t.Fatalf("audit actor = %d err=%v, want %d", auditActor, err, fx.user.ID)
	}
}

func TestSettingsVisibilityAndAskAgainApplyOnlyToNewProjects(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	configureServerLimits(t, fx, serverSettingsWith(func(settings *serverconfig.Settings) {
		settings.Defaults.Project.Visibility = model.VisibilityInternal
		settings.Defaults.Project.Approvals = 2
		askAgain := false
		settings.Defaults.Project.AskAgain = &askAgain
	}))
	first, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "first", Name: "First"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject first: %v", err)
	}
	if first.Visibility != model.VisibilityInternal {
		t.Fatalf("default visibility = %q, want internal", first.Visibility)
	}
	compiledFirst := func(project model.Project) policypkg.ApprovalPolicy {
		t.Helper()
		compiled, err := fx.store.GetCompiledPolicy(ctx, project.ID)
		if err != nil {
			t.Fatalf("GetCompiledPolicy: %v", err)
		}
		var decoded policypkg.CompiledPolicy
		if err := json.Unmarshal(compiled.PolicyBlob, &decoded); err != nil {
			t.Fatalf("decode compiled policy: %v", err)
		}
		if decoded.Workflows.Approval == nil || decoded.Workflows.Approval.Needed == nil || decoded.Workflows.Approval.AskAgain == nil {
			t.Fatalf("compiled approval missing: %+v", decoded.Workflows.Approval)
		}
		return *decoded.Workflows.Approval
	}
	approval := compiledFirst(first)
	if *approval.Needed != 2 || *approval.AskAgain {
		t.Fatalf("first project approval = %+v, want needed 2 ask_again false", approval)
	}
	// Change defaults back; existing project settings must not change.
	configureServerLimits(t, fx, serverSettingsWith(func(settings *serverconfig.Settings) {
		settings.Defaults.Project.Visibility = model.VisibilityPrivate
		settings.Defaults.Project.Approvals = 1
	}))
	unchanged, err := fx.service.GetProject(ctx, fx.user, "first")
	if err != nil || unchanged.Visibility != model.VisibilityInternal {
		t.Fatalf("existing project visibility changed: %+v err=%v", unchanged, err)
	}
	approvalAfter := compiledFirst(first)
	if *approvalAfter.Needed != 2 || *approvalAfter.AskAgain {
		t.Fatalf("existing project approval changed: %+v", approvalAfter)
	}
	second, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "second", Name: "Second"}, apiMeta())
	if err != nil || second.Visibility != model.VisibilityPrivate {
		t.Fatalf("second project = %+v err=%v", second, err)
	}
	third, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "third", Name: "Third", Visibility: "public"}, apiMeta())
	if err != nil || third.Visibility != model.VisibilityPublic {
		t.Fatalf("explicit visibility project = %+v err=%v", third, err)
	}
	approvalSecond := compiledFirst(second)
	if *approvalSecond.Needed != 1 || !*approvalSecond.AskAgain {
		t.Fatalf("second project approval = %+v, want defaults 1/true", approvalSecond)
	}
}

func TestSettingsMinPasswordLengthAndSessionHoursEffects(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	oldUser, err := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{
		Username: "olduser", Email: "olduser@example.test", Password: "abcdefgh",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateUser olduser: %v", err)
	}
	oldSession, err := fx.service.Login(ctx, service.LoginInput{Username: "olduser", Password: "abcdefgh"}, apiMeta())
	if err != nil {
		t.Fatalf("Login olduser: %v", err)
	}
	oldExpires, err := time.Parse(time.RFC3339Nano, oldSession.ExpiresAt)
	if err != nil {
		t.Fatalf("parse old session expiry: %v", err)
	}
	if oldExpires.Sub(time.Now().UTC()) < 11*time.Hour || oldExpires.Sub(time.Now().UTC()) > 13*time.Hour {
		t.Fatalf("old session expiry = %v, want about 12h", oldExpires)
	}

	configureServerLimits(t, fx, serverSettingsWith(func(settings *serverconfig.Settings) {
		minLen := 12
		hours := 168
		settings.Defaults.User.MinPasswordLength = &minLen
		settings.Defaults.User.SessionHours = &hours
	}))
	shortUser, shortErr := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{
		Username: "short", Email: "short@example.test", Password: "123456789",
	}, apiMeta())
	if model.Code(shortErr) != "invalid_password" || shortUser.ID != 0 {
		t.Fatalf("short password CreateUser = %+v err=%v", shortUser, shortErr)
	}
	var domainErr *model.Error
	if !errorsAs(shortErr, &domainErr) || domainErr.Details["minLength"] != 12 ||
		!strings.Contains(domainErr.Message, "12 and 256") {
		t.Fatalf("short password error details = %+v err=%v", domainErr, shortErr)
	}
	if _, err := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{
		Username: "longpass", Email: "longpass@example.test", Password: "123456789012",
	}, apiMeta()); err != nil {
		t.Fatalf("CreateUser with new minimum: %v", err)
	}
	// Existing passwords keep working regardless of the new minimum.
	if _, err := fx.service.Login(ctx, service.LoginInput{Username: "olduser", Password: "abcdefgh"}, apiMeta()); err != nil {
		t.Fatalf("existing password login after minimum increase: %v", err)
	}
	if authenticated, ok, err := fx.service.AuthenticateBearerToken(ctx, oldSession.Token); err != nil || !ok || authenticated.ID != oldUser.ID {
		t.Fatalf("running session after setting change = %+v ok=%v err=%v", authenticated, ok, err)
	}
	newSession, err := fx.service.Login(ctx, service.LoginInput{Username: "olduser", Password: "abcdefgh"}, apiMeta())
	if err != nil {
		t.Fatalf("new login after session_hours change: %v", err)
	}
	newExpires, err := time.Parse(time.RFC3339Nano, newSession.ExpiresAt)
	if err != nil {
		t.Fatalf("parse new session expiry: %v", err)
	}
	if newExpires.Sub(time.Now().UTC()) < 167*time.Hour || newExpires.Sub(time.Now().UTC()) > 169*time.Hour {
		t.Fatalf("new session expiry = %v, want about 168h", newExpires)
	}
	oldAfter, ok, err := fx.service.AuthenticateBearerToken(ctx, oldSession.Token)
	if err != nil || !ok || oldAfter.ID != oldUser.ID {
		t.Fatalf("old running session no longer valid: %+v ok=%v err=%v", oldAfter, ok, err)
	}
}
