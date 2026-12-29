package service_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func TestProjectTeamsAndApprovalSettingsEndpoints(t *testing.T) {
	fx, owner, alice, _, _, dave, project, _, _ := workflowRepoFixture(t)
	ctx := context.Background()

	teams, err := fx.service.ListProjectTeams(ctx, owner, "work")
	if err != nil {
		t.Fatalf("ListProjectTeams owner: %v", err)
	}
	if teams.ProjectSlug != "work" || len(teams.Teams) != 3 {
		t.Fatalf("unexpected teams result: %+v", teams)
	}
	wantSlugs := []string{"managers", "mechanical", "product-team"}
	for i, team := range teams.Teams {
		if team.Slug != wantSlugs[i] || team.Name == "" {
			t.Fatalf("team[%d] = %+v, want slug %q with name", i, team, wantSlugs[i])
		}
	}
	if _, err := fx.service.ListProjectTeams(ctx, alice, "work"); err != nil {
		t.Fatalf("member ListProjectTeams: %v", err)
	}
	if _, err := fx.service.ListProjectTeams(ctx, dave, "work"); model.Code(err) != "forbidden" {
		t.Fatalf("outsider teams code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ListProjectTeams(ctx, owner, "missing-project"); model.Code(err) != "not_found" {
		t.Fatalf("missing project teams code = %q, want not_found", model.Code(err))
	}

	// Default template resolves to explicit managers/needed 1/ask_again true.
	settings, err := fx.service.EffectiveApprovalPolicy(ctx, owner, "work")
	if err != nil {
		t.Fatalf("EffectiveApprovalPolicy default: %v", err)
	}
	if settings.Team != "managers" || settings.Needed != 1 || !settings.AskAgain || settings.Defaulted || settings.Reason != "" {
		t.Fatalf("unexpected default approval settings: %+v", settings)
	}
	// Configured approval settings are resolved from compiled policy.
	defaultFiles, err := defaultPolicyFilesForTest()
	if err != nil {
		t.Fatalf("default template: %v", err)
	}
	zeroWorkflow := strings.Replace(string(defaultFiles["workflows/repo-lifecycle.yaml"]), "  needed: 1\n", "  needed: 0\n", 1)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(zeroWorkflow), "approval-settings-zero")
	settings, err = fx.service.EffectiveApprovalPolicy(ctx, owner, "work")
	if err != nil || settings.Needed != 0 || settings.Team != "managers" || settings.Defaulted {
		t.Fatalf("configured approval settings = %+v err=%v", settings, err)
	}

	// Reset explicit policy to needed 1 for deterministic PUT defaults.
	defaultWorkflow := defaultFiles["workflows/repo-lifecycle.yaml"]
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", defaultWorkflow, "approval-settings-one")
	configMainBefore := branchHead(t, fx, project.ConfigRepoID, "main")

	first, err := fx.service.UpdateApprovalSettings(ctx, owner, "work", service.ApprovalSettingsUpdateInput{
		Team: "managers", Needed: 0, AskAgain: false,
	}, apiMeta())
	if err != nil {
		t.Fatalf("UpdateApprovalSettings 0: %v", err)
	}
	if !first.Created || first.Updated || first.Number <= 0 || first.Branch == "" || first.PullRequestNumber != first.Number ||
		first.PullRequestBranch != first.Branch || first.RepoID != project.ConfigRepoID || first.State != "open" ||
		first.PullRequest.Number != first.Number || first.PullRequest.Branch != first.Branch {
		t.Fatalf("unexpected first update result: %+v", first)
	}
	if got := branchHead(t, fx, project.ConfigRepoID, "main"); got != configMainBefore {
		t.Fatalf("default branch mutated directly: before=%s after=%s", configMainBefore, got)
	}
	branchContent, ok := repoFileContent(t, fx, project.ConfigRepoID, first.Branch, "workflows/repo-lifecycle.yaml")
	if !ok || !strings.Contains(string(branchContent), "  needed: 0\n") || !strings.Contains(string(branchContent), "  ask_again: false\n") ||
		!strings.Contains(string(branchContent), "  team: managers\n") {
		t.Fatalf("branch approval YAML not updated: ok=%v content=%s", ok, branchContent)
	}
	pr, err := fx.service.GetPullRequest(ctx, owner, project.ConfigRepoID, first.Number)
	if err != nil || pr.State != "open" || pr.SourceBranch != first.Branch || pr.TargetBranch != "main" {
		t.Fatalf("config approval PR = %+v err=%v", pr, err)
	}
	// Default branch remained authoritative until the config PR is merged.
	settings, err = fx.service.EffectiveApprovalPolicy(ctx, owner, "work")
	if err != nil || settings.Needed != 1 {
		t.Fatalf("effective settings changed before merge: %+v err=%v", settings, err)
	}

	values := []struct {
		needed   int
		askAgain bool
	}{
		{2, true},
		{3, false},
		{1, true},
	}
	for _, value := range values {
		updated, err := fx.service.UpdateApprovalSettings(ctx, owner, "work", service.ApprovalSettingsUpdateInput{
			Team: "managers", Needed: value.needed, AskAgain: value.askAgain,
		}, apiMeta())
		if err != nil {
			t.Fatalf("UpdateApprovalSettings %d: %v", value.needed, err)
		}
		if updated.Created || !updated.Updated || updated.Number != first.Number || updated.Branch != first.Branch || updated.RepoID != project.ConfigRepoID {
			t.Fatalf("unexpected update result for needed=%d: %+v", value.needed, updated)
		}
		content, ok := repoFileContent(t, fx, project.ConfigRepoID, updated.Branch, "workflows/repo-lifecycle.yaml")
		if !ok || !strings.Contains(string(content), "  needed: "+itoaForTest(value.needed)+"\n") ||
			!strings.Contains(string(content), "  ask_again: "+boolString(value.askAgain)+"\n") ||
			!strings.Contains(string(content), "  team: managers\n") {
			t.Fatalf("branch YAML for needed=%d ask_again=%t = %s", value.needed, value.askAgain, content)
		}
		if got := branchHead(t, fx, project.ConfigRepoID, "main"); got != configMainBefore {
			t.Fatalf("default branch mutated on update needed=%d", value.needed)
		}
	}

	// Invalid team and needed values are rejected with structured codes and do
	// not move the config branch.
	branchHeadBefore := branchHead(t, fx, project.ConfigRepoID, first.Branch)
	for _, tc := range []struct {
		name   string
		input  service.ApprovalSettingsUpdateInput
		expect string
	}{
		{"empty team", service.ApprovalSettingsUpdateInput{Team: "", Needed: 1, AskAgain: true}, "invalid_team"},
		{"unknown team", service.ApprovalSettingsUpdateInput{Team: "missing", Needed: 1, AskAgain: true}, "invalid_team"},
		{"negative needed", service.ApprovalSettingsUpdateInput{Team: "managers", Needed: -1, AskAgain: true}, "invalid_needed"},
		{"needed too high", service.ApprovalSettingsUpdateInput{Team: "managers", Needed: 4, AskAgain: true}, "invalid_needed"},
	} {
		if _, err := fx.service.UpdateApprovalSettings(ctx, owner, "work", tc.input, apiMeta()); model.Code(err) != tc.expect {
			t.Fatalf("%s code = %q, want %q (err=%v)", tc.name, model.Code(err), tc.expect, err)
		}
	}
	if got := branchHead(t, fx, project.ConfigRepoID, first.Branch); got != branchHeadBefore {
		t.Fatalf("invalid PUT moved config branch: before=%s after=%s", branchHeadBefore, got)
	}
	if _, err := fx.service.UpdateApprovalSettings(ctx, alice, "work", service.ApprovalSettingsUpdateInput{Team: "managers", Needed: 1, AskAgain: true}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("mechanical PUT settings code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.UpdateApprovalSettings(ctx, dave, "work", service.ApprovalSettingsUpdateInput{Team: "managers", Needed: 1, AskAgain: true}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("outsider PUT settings code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.UpdateApprovalSettings(ctx, owner, "missing-project", service.ApprovalSettingsUpdateInput{Team: "managers", Needed: 1, AskAgain: true}, apiMeta()); model.Code(err) != "not_found" {
		t.Fatalf("missing project PUT settings code = %q, want not_found", model.Code(err))
	}
}

func defaultPolicyFilesForTest() (map[string][]byte, error) {
	return policypkg.DefaultTemplateFiles()
}

func itoaForTest(value int) string {
	return strconv.Itoa(value)
}

func boolString(value bool) string {
	if value {
		return "true"
	}
	return "false"
}
