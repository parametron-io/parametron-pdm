package serverconfig

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
)

func intp(value int) *int       { return &value }
func boolp(value bool) *bool    { return &value }
func int64p(value int64) *int64 { return &value }

func TestServerYAMLNewKeysDefaultsRoundTripAndStrictWholeNumbers(t *testing.T) {
	oldFile := "version: 1\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 1\n"
	parsed, _, err := parseServerYAML([]byte(oldFile))
	if err != nil {
		t.Fatalf("parse old file: %v", err)
	}
	if parsed.Defaults.Project.Visibility != DefaultVisibility || parsed.Defaults.Project.AskAgain == nil || *parsed.Defaults.Project.AskAgain != DefaultAskAgain ||
		parsed.Defaults.User.MinPasswordLength == nil || *parsed.Defaults.User.MinPasswordLength != DefaultMinPasswordLength ||
		parsed.Defaults.User.SessionHours == nil || *parsed.Defaults.User.SessionHours != DefaultSessionHours {
		t.Fatalf("old file new defaults = %+v", parsed.Defaults)
	}

	full := "version: 1\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 2\n    visibility: internal\n    ask_again: false\n  user:\n    min_password_length: 12\n    session_hours: 720\n"
	fullParsed, _, err := parseServerYAML([]byte(full))
	if err != nil {
		t.Fatalf("parse full new keys: %v", err)
	}
	if fullParsed.Defaults.Project.Visibility != model.VisibilityInternal || fullParsed.Defaults.Project.AskAgain == nil || *fullParsed.Defaults.Project.AskAgain ||
		fullParsed.Defaults.User.MinPasswordLength == nil || *fullParsed.Defaults.User.MinPasswordLength != 12 ||
		fullParsed.Defaults.User.SessionHours == nil || *fullParsed.Defaults.User.SessionHours != 720 {
		t.Fatalf("full new keys = %+v", fullParsed.Defaults)
	}

	ctx := context.Background()
	dataDir := t.TempDir()
	manager := Load(ctx, dataDir, discardLogger())
	settings := BuiltinSettings()
	settings.Company = &Company{Name: "Acme", TimeZone: "UTC"}
	settings.Defaults.Project.Visibility = model.VisibilityInternal
	settings.Defaults.Project.AskAgain = boolp(false)
	settings.Defaults.User.MinPasswordLength = intp(16)
	settings.Defaults.User.SessionHours = intp(168)
	if err := manager.Save(ctx, testActor(), settings, testPNG(t)); err != nil {
		t.Fatalf("Save new keys: %v", err)
	}
	reloaded := Load(ctx, dataDir, discardLogger())
	got := reloaded.Settings()
	if got.Defaults.Project.Visibility != model.VisibilityInternal || got.Defaults.Project.AskAgain == nil || *got.Defaults.Project.AskAgain ||
		got.Defaults.User.MinPasswordLength == nil || *got.Defaults.User.MinPasswordLength != 16 ||
		got.Defaults.User.SessionHours == nil || *got.Defaults.User.SessionHours != 168 {
		t.Fatalf("reloaded new keys = %+v", got.Defaults)
	}
	text, err := reloaded.Snapshot().Text()
	if err != nil {
		t.Fatalf("Text: %v", err)
	}
	for _, want := range []string{"visibility: internal", "ask_again: false", "min_password_length: 16", "session_hours: 168", "logo: logo.png"} {
		if !strings.Contains(text, want) {
			t.Fatalf("text missing %q: %s", want, text)
		}
	}

	fractional := []string{
		"version: 1\ndefaults:\n  project:\n    approvals: 1.5\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n    storage_limit_gb: 1.5\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n    max_repositories: 1.5\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    max_projects: 1.5\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    min_password_length: 8.5\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    session_hours: 12.5\n",
	}
	for _, content := range fractional {
		if _, _, err := parseServerYAML([]byte(content)); err == nil {
			t.Fatalf("fractional setting accepted: %q", content)
		}
	}
	invalidNew := []string{
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n    visibility: public\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n    visibility: \"\"\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n    ask_again: nope\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    min_password_length: 7\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    min_password_length: 65\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    session_hours: 24\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  user:\n    session_hours: 0\n",
	}
	for _, content := range invalidNew {
		if _, _, err := parseServerYAML([]byte(content)); err == nil {
			t.Fatalf("invalid new setting accepted: %q", content)
		}
	}
}

func TestManagerAdminUpdatesRevisionNoCommitConflictLogoAndDiff(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	manager := Load(ctx, dataDir, discardLogger())
	actor := testActor()
	initial := manager.Snapshot()
	if initial.Revision != nil {
		t.Fatalf("initial revision = %v, want nil", initial.Revision)
	}
	initialText, err := initial.Text()
	if err != nil {
		t.Fatalf("initial Text: %v", err)
	}
	for _, want := range []string{"visibility: private", "ask_again: true", "min_password_length: 8", "session_hours: 12"} {
		if !strings.Contains(initialText, want) {
			t.Fatalf("initial text missing %q: %s", want, initialText)
		}
	}

	desired := BuiltinSettings()
	desired.Company = &Company{Name: "Acme", TimeZone: "UTC"}
	desired.Defaults.Project.Approvals = 2
	desired.Defaults.Project.StorageLimitGB = Limit{Set: true}
	desired.Defaults.Project.Visibility = model.VisibilityInternal
	desired.Defaults.Project.AskAgain = boolp(false)
	desired.Defaults.User.Role = model.RoleManager
	desired.Defaults.User.MinPasswordLength = intp(12)
	desired.Defaults.User.SessionHours = intp(168)
	result, err := manager.UpdateSettings(ctx, actor, nil, desired)
	if err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	if !result.Changed || result.Snapshot.Revision == nil {
		t.Fatalf("UpdateSettings result = %+v", result)
	}
	rev1 := *result.Snapshot.Revision
	expectedChanges := map[string]struct {
		old any
		new any
	}{
		"company.name":                      {nil, "Acme"},
		"company.time_zone":                 {nil, "UTC"},
		"defaults.project.approvals":        {1, 2},
		"defaults.project.storage_limit_gb": {int64(20), nil},
		"defaults.project.visibility":       {"private", "internal"},
		"defaults.project.ask_again":        {true, false},
		"defaults.user.role":                {"member", "manager"},
		"defaults.user.min_password_length": {8, 12},
		"defaults.user.session_hours":       {12, 168},
	}
	for key, want := range expectedChanges {
		change, ok := result.Changes[key]
		if !ok || change.Old != want.old || change.New != want.new {
			t.Fatalf("change %s = %+v ok=%v, want old=%v new=%v", key, change, ok, want.old, want.new)
		}
	}
	if _, ok := result.Changes["defaults.project.max_repositories"]; ok {
		t.Fatalf("unchanged max_repositories present in changes: %+v", result.Changes)
	}
	repoDir := RepoPath(dataDir)
	head1, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || !exists || head1 != rev1 {
		t.Fatalf("Head = %q exists=%v err=%v, want %s", head1, exists, err, rev1)
	}
	content, err := gitstore.FileContentAtCommit(ctx, repoDir, rev1, SettingsFile)
	if err != nil {
		t.Fatalf("read server.yaml: %v", err)
	}
	text, err := result.Snapshot.Text()
	if err != nil || string(content) != text {
		t.Fatalf("text mismatch saved=%q text=%q err=%v", content, text, err)
	}
	meta, err := gitstore.GetCommit(ctx, repoDir, rev1)
	if err != nil || meta.AuthorName != actor.Username || meta.AuthorEmail != actor.Email {
		t.Fatalf("commit author = %+v err=%v", meta, err)
	}

	noChange, err := manager.UpdateSettings(ctx, actor, &rev1, desired)
	if err != nil || noChange.Changed || len(noChange.Changes) != 0 || noChange.Snapshot.Revision == nil || *noChange.Snapshot.Revision != rev1 {
		t.Fatalf("same-value update = %+v err=%v", noChange, err)
	}
	if head, _, _ := gitstore.Head(ctx, repoDir, "main"); head != rev1 {
		t.Fatalf("same-value update changed head: %s != %s", head, rev1)
	}
	if _, err := manager.UpdateSettings(ctx, actor, nil, desired); model.Code(err) != "settings_changed" {
		t.Fatalf("stale update code = %q err=%v", model.Code(err), err)
	}
	if head, _, _ := gitstore.Head(ctx, repoDir, "main"); head != rev1 {
		t.Fatalf("stale update changed head: %s != %s", head, rev1)
	}

	png := testPNG(t)
	logoResult, err := manager.UpdateLogo(ctx, actor, &rev1, png)
	if err != nil {
		t.Fatalf("UpdateLogo: %v", err)
	}
	if !logoResult.Changed || !logoResult.Snapshot.HasLogo() || logoResult.Snapshot.Revision == nil || *logoResult.Snapshot.Revision == rev1 {
		t.Fatalf("UpdateLogo result = %+v", logoResult)
	}
	if change := logoResult.Changes["company.logo"]; change.Old != nil || change.New != LogoPNGFile {
		t.Fatalf("logo change = %+v", change)
	}
	rev2 := *logoResult.Snapshot.Revision
	logoText, _ := logoResult.Snapshot.Text()
	if !strings.Contains(logoText, "logo: logo.png") {
		t.Fatalf("logo text missing logo line: %s", logoText)
	}
	sameLogo, err := manager.UpdateLogo(ctx, actor, &rev2, png)
	if err != nil || sameLogo.Changed || *sameLogo.Snapshot.Revision != rev2 {
		t.Fatalf("same logo update = %+v err=%v", sameLogo, err)
	}
	if _, err := manager.DeleteLogo(ctx, actor, &rev1); model.Code(err) != "settings_changed" {
		t.Fatalf("stale delete logo code = %q err=%v", model.Code(err), err)
	}
	preserved, err := manager.UpdateSettings(ctx, actor, &rev2, desired)
	if err != nil || preserved.Changed || !preserved.Snapshot.HasLogo() {
		t.Fatalf("same settings with logo = %+v err=%v", preserved, err)
	}
	deleted, err := manager.DeleteLogo(ctx, actor, &rev2)
	if err != nil || !deleted.Changed || deleted.Snapshot.HasLogo() {
		t.Fatalf("DeleteLogo = %+v err=%v", deleted, err)
	}
	if change := deleted.Changes["company.logo"]; change.Old != LogoPNGFile || change.New != nil {
		t.Fatalf("logo delete change = %+v", change)
	}
	rev3 := *deleted.Snapshot.Revision
	deletedAgain, err := manager.DeleteLogo(ctx, actor, &rev3)
	if err != nil || deletedAgain.Changed || *deletedAgain.Snapshot.Revision != rev3 {
		t.Fatalf("same delete logo = %+v err=%v", deletedAgain, err)
	}
	_ = bytes.Equal
}

func TestManagerCommitAndMemorySurviveCanceledRequestContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	manager := Load(context.Background(), t.TempDir(), discardLogger())
	manager.beforeCommitHook = cancel
	settings := testSettings()
	result, err := manager.UpdateSettings(ctx, testActor(), nil, settings)
	if err != nil {
		t.Fatalf("UpdateSettings after context cancel: %v", err)
	}
	if !result.Changed || result.Snapshot.Revision == nil {
		t.Fatalf("UpdateSettings result = %+v", result)
	}
	if ctx.Err() == nil {
		t.Fatal("test canceller did not cancel request context")
	}
	snapshot := manager.Snapshot()
	if snapshot.Revision == nil || *snapshot.Revision != *result.Snapshot.Revision || snapshot.Settings.Company == nil ||
		snapshot.Settings.Company.Name != "Acme Machinery" {
		t.Fatalf("memory snapshot not updated after canceled request: %+v", snapshot)
	}
	head, exists, err := gitstore.Head(context.Background(), RepoPath(manager.dataDir), "main")
	if err != nil || !exists || head != *snapshot.Revision {
		t.Fatalf("Head = %q exists=%v err=%v want %s", head, exists, err, *snapshot.Revision)
	}
}

func TestManagerFailedSaveLeavesStateAndBusyTimeout(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	manager := Load(ctx, dataDir, discardLogger())
	base := testSettings()
	png := testPNG(t)
	if err := manager.Save(ctx, testActor(), base, png); err != nil {
		t.Fatalf("Save baseline: %v", err)
	}
	before := manager.Snapshot()
	if before.Revision == nil {
		t.Fatal("baseline Save did not record revision")
	}
	repoDir := RepoPath(dataDir)
	headBefore, _, _ := gitstore.Head(ctx, repoDir, "main")
	contentBefore, _ := gitstore.FileContentAtCommit(ctx, repoDir, headBefore, SettingsFile)

	bad := BuiltinSettings()
	bad.Defaults.Project.Approvals = 9
	if _, err := manager.UpdateSettings(ctx, testActor(), before.Revision, bad); model.Code(err) != "invalid_request" {
		t.Fatalf("invalid settings code = %q err=%v", model.Code(err), err)
	}
	noCompany := BuiltinSettings()
	if _, err := manager.UpdateSettings(ctx, testActor(), before.Revision, noCompany); model.Code(err) != "invalid_request" {
		t.Fatalf("company removal with logo code = %q err=%v", model.Code(err), err)
	}
	validChanged := base
	validChanged.Defaults.Project.Approvals = 3
	stale := "deadbeef"
	if _, err := manager.UpdateSettings(ctx, testActor(), &stale, validChanged); model.Code(err) != "settings_changed" {
		t.Fatalf("stale update code = %q err=%v", model.Code(err), err)
	}
	if _, err := manager.UpdateLogo(ctx, testActor(), before.Revision, []byte("not a png")); model.Code(err) != "invalid_request" {
		t.Fatalf("invalid logo code = %q err=%v", model.Code(err), err)
	}
	assertUnchanged := func() {
		t.Helper()
		after := manager.Snapshot()
		if (after.Revision == nil) != (before.Revision == nil) || (after.Revision != nil && *after.Revision != *before.Revision) ||
			after.LogoFilename != before.LogoFilename || !bytes.Equal(after.Logo, before.Logo) ||
			!settingsEqual(after.Settings, before.Settings) {
			t.Fatalf("failed save changed snapshot: before=%+v after=%+v", before, after)
		}
		headAfter, _, _ := gitstore.Head(ctx, repoDir, "main")
		if headAfter != headBefore {
			t.Fatalf("failed save changed head: %s != %s", headAfter, headBefore)
		}
		contentAfter, _ := gitstore.FileContentAtCommit(ctx, repoDir, headAfter, SettingsFile)
		if !bytes.Equal(contentAfter, contentBefore) {
			t.Fatal("failed save changed server.yaml")
		}
	}
	assertUnchanged()

	manager.lockTimeout = 50 * time.Millisecond
	release, err := AcquireLock(ctx, dataDir)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	start := time.Now()
	if _, err := manager.UpdateSettings(ctx, testActor(), before.Revision, validChanged); model.Code(err) != "settings_busy" {
		release()
		t.Fatalf("busy update code = %q err=%v", model.Code(err), err)
	}
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond || elapsed > time.Second {
		release()
		t.Fatalf("busy wait elapsed = %v", elapsed)
	}
	assertUnchanged()
	release()
	result, err := manager.UpdateSettings(ctx, testActor(), before.Revision, validChanged)
	if err != nil || !result.Changed {
		t.Fatalf("update after release = %+v err=%v", result, err)
	}
}
