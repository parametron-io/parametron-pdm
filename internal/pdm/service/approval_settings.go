package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/store"
)

const (
	approvalSettingsBranch = "approval-settings"
	approvalSettingsPath   = "workflows/repo-lifecycle.yaml"
)

// ApprovalSettingsUpdateInput is the minimal approval settings update payload.
type ApprovalSettingsUpdateInput struct {
	Team     string `json:"team"`
	Needed   int    `json:"needed"`
	AskAgain bool   `json:"ask_again"`
}

// ApprovalSettingsPRSummary is the config-repository pull request opened or
// updated for an approval settings change.
type ApprovalSettingsPRSummary struct {
	Number            int    `json:"number"`
	PullRequestNumber int    `json:"pull_request_number"`
	Branch            string `json:"branch"`
	PullRequestBranch string `json:"pull_request_branch"`
	TargetBranch      string `json:"target_branch"`
	State             string `json:"state"`
	Title             string `json:"title"`
	RepoID            int64  `json:"repo_id"`
	CommitSHA         string `json:"commit_sha,omitempty"`
	Created           bool   `json:"created"`
	Updated           bool   `json:"updated"`
}

// ApprovalSettingsUpdateResult returns the created/updated config PR summary
// both at top level and nested under pull_request for typed clients.
type ApprovalSettingsUpdateResult struct {
	ApprovalSettingsPRSummary
	PullRequest ApprovalSettingsPRSummary `json:"pull_request"`
}

// ListProjectTeams returns the project's compiled team slugs and names in
// deterministic slug order with safe fields only.
func (s *Service) ListProjectTeams(ctx context.Context, actor model.User, projectSlug string) (ProjectTeamsResult, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return ProjectTeamsResult{}, err
	}
	if !access.Visible || !(access.Admin || access.Member) {
		return ProjectTeamsResult{}, model.ErrForbidden
	}
	teams := make([]model.ProjectTeam, 0)
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return ProjectTeamsResult{ProjectSlug: project.Slug, Teams: teams}, nil
		}
		return ProjectTeamsResult{}, wrapPolicyStorageError(err)
	}
	for _, team := range compiled.RBAC.Teams {
		teams = append(teams, model.ProjectTeam{Slug: team.Slug, Name: team.Name})
	}
	sort.Slice(teams, func(i, j int) bool {
		if teams[i].Slug != teams[j].Slug {
			return teams[i].Slug < teams[j].Slug
		}
		return teams[i].Name < teams[j].Name
	})
	return ProjectTeamsResult{ProjectSlug: project.Slug, Teams: teams}, nil
}

// UpdateApprovalSettings validates the requested approval settings through the
// existing policy compiler and opens or updates the approval-settings pull
// request in the project's .parametron config repository. The default branch
// is never mutated directly.
func (s *Service) UpdateApprovalSettings(
	ctx context.Context,
	actor model.User,
	projectSlug string,
	input ApprovalSettingsUpdateInput,
	meta RequestMeta,
) (ApprovalSettingsUpdateResult, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return ApprovalSettingsUpdateResult{}, err
	}
	if access.Archived {
		return ApprovalSettingsUpdateResult{}, model.ErrProjectArchived
	}
	if !access.Visible || !access.allows(PermissionPolicyAdmin) {
		return ApprovalSettingsUpdateResult{}, model.ErrForbidden
	}
	team := strings.TrimSpace(input.Team)
	if team == "" {
		return ApprovalSettingsUpdateResult{}, model.NewErrorWithDetails("invalid_team", "team must name a defined project team", map[string]any{"team": input.Team})
	}
	if input.Needed < 0 || input.Needed > 3 {
		return ApprovalSettingsUpdateResult{}, model.NewErrorWithDetails("invalid_needed", "needed must be an integer between 0 and 3", map[string]any{"needed": input.Needed, "min": 0, "max": 3})
	}
	configRepo, err := s.configRepository(ctx, project)
	if err != nil {
		return ApprovalSettingsUpdateResult{}, err
	}
	repoDir := gitstore.BarePath(s.gitRoot, configRepo.ID)
	defaultHead, defaultExists, err := gitstore.Head(ctx, repoDir, configRepo.DefaultBranch)
	if err != nil {
		return ApprovalSettingsUpdateResult{}, model.NewError("storage_failed", "read config repository head failed")
	}
	if !defaultExists || defaultHead == "" {
		return ApprovalSettingsUpdateResult{}, model.ErrConfigRepoNotFound
	}

	openPR, err := s.findOpenApprovalSettingsPR(ctx, configRepo.ID)
	if err != nil {
		return ApprovalSettingsUpdateResult{}, err
	}
	branch := ""
	if openPR != nil {
		branch = openPR.SourceBranch
	} else {
		branch = approvalSettingsBranch
		branchHead, branchExists, err := gitstore.Head(ctx, repoDir, branch)
		if err != nil {
			return ApprovalSettingsUpdateResult{}, model.NewError("storage_failed", "read config branch head failed")
		}
		if branchExists && branchHead != "" {
			// A stale branch without an open PR must not be reused because it may
			// be based on an older default head.
			branch = fmt.Sprintf("%s-%d", approvalSettingsBranch, time.Now().UTC().UnixNano())
		}
	}

	baseCommit := defaultHead
	if openPR != nil {
		branchHead, exists, err := gitstore.Head(ctx, repoDir, branch)
		if err != nil {
			return ApprovalSettingsUpdateResult{}, model.NewError("storage_failed", "read config branch head failed")
		}
		if !exists || branchHead == "" {
			return ApprovalSettingsUpdateResult{}, model.NewError("branch_not_found", "approval settings pull request branch is missing")
		}
		baseCommit = branchHead
	}
	baseFiles, err := s.loadConfigRepoFiles(ctx, configRepo.ID, baseCommit)
	if err != nil {
		return ApprovalSettingsUpdateResult{}, err
	}
	existingYAML, ok := baseFiles[approvalSettingsPath]
	if !ok {
		return ApprovalSettingsUpdateResult{}, model.NewErrorWithDetails("invalid_policy", "config snapshot is missing the repository workflow policy", map[string]any{"path": approvalSettingsPath})
	}
	baseCompiled, baseResult := policypkg.Compile(baseFiles)
	if baseResult.Valid {
		if _, exists := compiledTeam(baseCompiled, team); !exists {
			return ApprovalSettingsUpdateResult{}, model.NewErrorWithDetails("invalid_team", "team is not defined in rbac/teams.yaml", map[string]any{"team": team})
		}
	} else {
		// Still reject unknown teams using the parsed team catalog when available.
		for _, diagnostic := range baseResult.Diagnostics {
			if diagnostic.Path == "approval.team" || strings.HasSuffix(diagnostic.Path, ".team") {
				// fall through to compiler diagnostics below
				break
			}
		}
	}
	updatedYAML, err := applyApprovalSettingsYAML(existingYAML, team, input.Needed, input.AskAgain)
	if err != nil {
		return ApprovalSettingsUpdateResult{}, model.NewError("invalid_policy", "approval settings could not be applied to policy YAML")
	}
	candidate := make(map[string][]byte, len(baseFiles))
	for path, content := range baseFiles {
		candidate[path] = content
	}
	candidate[approvalSettingsPath] = updatedYAML
	compiled, validation := policypkg.Compile(candidate)
	if validation.Valid {
		protection, protectionErr := s.policyProtectionDiagnostics(ctx, project.ID, compiled)
		if protectionErr != nil {
			return ApprovalSettingsUpdateResult{}, wrapPolicyStorageError(protectionErr)
		}
		if len(protection) > 0 {
			validation = policypkg.ValidationResult{
				Valid:       false,
				Diagnostics: policypkg.SortDiagnostics(append(validation.Diagnostics, protection...)),
			}
		}
	}
	if !validation.Valid {
		for _, diagnostic := range validation.Diagnostics {
			if diagnostic.Path == "approval.team" && diagnostic.Code == "unknown_reference" {
				return ApprovalSettingsUpdateResult{}, model.NewErrorWithDetails("invalid_team", "team is not defined in rbac/teams.yaml", map[string]any{"team": team, "diagnostics": validation.Diagnostics})
			}
			if diagnostic.Path == "approval.needed" {
				return ApprovalSettingsUpdateResult{}, model.NewErrorWithDetails("invalid_needed", "needed must be an integer between 0 and 3", map[string]any{"needed": input.Needed, "diagnostics": validation.Diagnostics})
			}
		}
		return ApprovalSettingsUpdateResult{}, model.NewErrorWithDetails("invalid_policy", "approval settings failed policy validation", map[string]any{"diagnostics": validation.Diagnostics})
	}

	contentChanged := !bytes.Equal(existingYAML, updatedYAML)
	commitSHA := baseCommit
	if openPR == nil {
		if _, branchExists, err := gitstore.Head(ctx, repoDir, branch); err != nil {
			return ApprovalSettingsUpdateResult{}, model.NewError("storage_failed", "read config branch head failed")
		} else if !branchExists {
			if _, err := s.CreateBranch(ctx, actor, configRepo.ID, CreateBranchInput{Name: branch, StartPoint: configRepo.DefaultBranch}, meta); err != nil {
				return ApprovalSettingsUpdateResult{}, err
			}
		}
	}
	if contentChanged {
		checkout, err := s.Checkout(ctx, actor, configRepo.ID, CheckoutInput{
			Scope: "file", Branch: branch, Paths: []string{approvalSettingsPath},
		}, meta)
		if err != nil {
			return ApprovalSettingsUpdateResult{}, err
		}
		releaseLock := func() {
			if checkout.LockGroupID != "" {
				_, _ = s.ReleaseLockGroup(ctx, actor, configRepo.ID, checkout.LockGroupID, meta)
			}
		}
		defer releaseLock()
		digestBytes := sha256.Sum256(updatedYAML)
		digest := hex.EncodeToString(digestBytes[:])
		if _, err := s.objects.Put(ctx, digest, bytes.NewReader(updatedYAML)); err != nil {
			return ApprovalSettingsUpdateResult{}, model.NewError("storage_failed", "store updated policy object failed")
		}
		checkedIn, err := s.Checkin(ctx, actor, configRepo.ID, CheckinInput{
			Branch:         branch,
			BaseCommitSHA:  checkout.BaseCommitSHA,
			IdempotencyKey: fmt.Sprintf("approval-settings-%d", time.Now().UTC().UnixNano()),
			Message:        fmt.Sprintf("Update approval settings: team=%s needed=%d ask_again=%t", team, input.Needed, input.AskAgain),
			Changes:        []model.CheckinChange{{Path: approvalSettingsPath, Action: string(model.ActionModify), SHA256: digest}},
		}, meta)
		if err != nil {
			return ApprovalSettingsUpdateResult{}, err
		}
		commitSHA = checkedIn.CommitSHA
		releaseLock()
	}

	created := false
	pr := openPR
	if pr == nil {
		createdPR, err := s.CreatePullRequest(ctx, actor, configRepo.ID, CreatePullRequestInput{
			Title:        "Update approval policy settings",
			Body:         fmt.Sprintf("Approval settings requested via PDM settings API.\n\nteam: %s\nneeded: %d\nask_again: %t\n", team, input.Needed, input.AskAgain),
			SourceBranch: branch,
			TargetBranch: configRepo.DefaultBranch,
		}, meta)
		if err != nil {
			return ApprovalSettingsUpdateResult{}, err
		}
		pr = &createdPR
		created = true
	}
	summary := ApprovalSettingsPRSummary{
		Number:            pr.Number,
		PullRequestNumber: pr.Number,
		Branch:            branch,
		PullRequestBranch: branch,
		TargetBranch:      configRepo.DefaultBranch,
		State:             pr.State,
		Title:             pr.Title,
		RepoID:            configRepo.ID,
		CommitSHA:         commitSHA,
		Created:           created,
		Updated:           !created,
	}
	return ApprovalSettingsUpdateResult{ApprovalSettingsPRSummary: summary, PullRequest: summary}, nil
}

func (s *Service) findOpenApprovalSettingsPR(ctx context.Context, repoID int64) (*model.WorkItem, error) {
	items, err := s.store.ListWorkItems(ctx, repoID, store.WorkItemListFilter{Kind: "pr", State: "open"})
	if err != nil {
		return nil, wrapWorkItemStorage(err)
	}
	var matched *model.WorkItem
	for i := range items {
		item := items[i]
		if item.SourceBranch != approvalSettingsBranch && !strings.HasPrefix(item.SourceBranch, approvalSettingsBranch+"-") {
			continue
		}
		if matched == nil || item.Number < matched.Number {
			copyItem := item
			matched = &copyItem
		}
	}
	return matched, nil
}

func applyApprovalSettingsYAML(existing []byte, team string, needed int, askAgain bool) ([]byte, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(existing, &root); err != nil {
		return nil, err
	}
	if len(root.Content) == 0 {
		return nil, fmt.Errorf("empty policy document")
	}
	document := &root
	if document.Kind == yaml.DocumentNode {
		if len(document.Content) == 0 {
			return nil, fmt.Errorf("empty policy document")
		}
		document = document.Content[0]
	}
	if document.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("policy document must be a mapping")
	}
	approval := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	approval.Content = append(approval.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "team"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: team},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "needed"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(needed)},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "ask_again"},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(askAgain)},
	)
	replaced := false
	for i := 0; i+1 < len(document.Content); i += 2 {
		if document.Content[i].Value == "approval" {
			document.Content[i+1] = approval
			replaced = true
			break
		}
	}
	if !replaced {
		keyNode := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "approval"}
		insertAt := 0
		for i := 0; i+1 < len(document.Content); i += 2 {
			if document.Content[i].Value == "kind" {
				insertAt = i + 2
				break
			}
		}
		content := make([]*yaml.Node, 0, len(document.Content)+2)
		content = append(content, document.Content[:insertAt]...)
		content = append(content, keyNode, approval)
		content = append(content, document.Content[insertAt:]...)
		document.Content = content
	}
	var output bytes.Buffer
	encoder := yaml.NewEncoder(&output)
	encoder.SetIndent(2)
	if err := encoder.Encode(&root); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return output.Bytes(), nil
}
