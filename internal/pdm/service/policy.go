package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/store"
)

// PolicyCompileResult reports one config-policy compile attempt.
type PolicyCompileResult struct {
	Valid           bool                   `json:"valid"`
	ConfigCommitSHA string                 `json:"config_commit_sha"`
	Diagnostics     []policypkg.Diagnostic `json:"diagnostics"`
	Degraded        bool                   `json:"degraded"`
}

// ValidateProjectPolicy validates a candidate config file snapshot without
// persisting anything. A nil files map validates the current config repository
// head; a non-nil map validates that snapshot. Requires policy:admin.
func (s *Service) ValidateProjectPolicy(ctx context.Context, actor model.User, projectSlug string, files map[string]string) (policypkg.ValidationResult, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return policypkg.ValidationResult{}, err
	}
	if !access.Visible || !(access.allows(PermissionPolicyAdmin) || (access.Archived && access.allowsIgnoringArchive(PermissionPolicyAdmin))) {
		return policypkg.ValidationResult{}, model.ErrForbidden
	}
	var snapshot map[string][]byte
	if files == nil {
		repo, err := s.configRepository(ctx, project)
		if err != nil {
			return policypkg.ValidationResult{}, err
		}
		repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
		head, exists, err := gitstore.Head(ctx, repoDir, repo.DefaultBranch)
		if err != nil {
			return policypkg.ValidationResult{}, model.NewError("storage_failed", "read config repository head failed")
		}
		if !exists {
			return policypkg.ValidationResult{}, model.ErrConfigRepoNotFound
		}
		configFiles, err := s.loadConfigRepoFiles(ctx, repo.ID, head)
		if err != nil {
			return policypkg.ValidationResult{}, err
		}
		snapshot = configFiles
	} else {
		snapshot = make(map[string][]byte, len(files))
		for path, content := range files {
			snapshot[path] = []byte(content)
		}
	}
	compiled, result := policypkg.Compile(snapshot)
	if result.Valid {
		protectionDiagnostics, err := s.policyProtectionDiagnostics(ctx, project.ID, compiled)
		if err != nil {
			return policypkg.ValidationResult{}, wrapPolicyStorageError(err)
		}
		if len(protectionDiagnostics) > 0 {
			result = policypkg.ValidationResult{
				Valid:       false,
				Diagnostics: policypkg.SortDiagnostics(append(result.Diagnostics, protectionDiagnostics...)),
			}
		}
	}
	return result, nil
}

// CompileProjectPolicy is the compile hook reused after config-repo changes
// and later by config-repo PR release. An empty commitSHA compiles the current
// config repository default-branch head.
func (s *Service) CompileProjectPolicy(
	ctx context.Context,
	actor model.User,
	projectSlug string,
	commitSHA string,
	meta RequestMeta,
) (PolicyCompileResult, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return PolicyCompileResult{}, err
	}
	if !access.Visible || !access.allows(PermissionPolicyAdmin) {
		return PolicyCompileResult{}, model.ErrForbidden
	}
	repo, err := s.configRepository(ctx, project)
	if err != nil {
		return PolicyCompileResult{}, err
	}
	targetCommit := strings.TrimSpace(commitSHA)
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	if targetCommit == "" {
		head, exists, err := gitstore.Head(ctx, repoDir, repo.DefaultBranch)
		if err != nil {
			return PolicyCompileResult{}, model.NewError("storage_failed", "read config repository head failed")
		}
		if !exists {
			return PolicyCompileResult{}, model.ErrConfigRepoNotFound
		}
		targetCommit = head
	} else {
		if err := validateBaseCommit(targetCommit); err != nil {
			return PolicyCompileResult{}, err
		}
		exists, err := gitstore.CommitExists(ctx, repoDir, targetCommit)
		if err != nil {
			return PolicyCompileResult{}, model.NewError("storage_failed", "read config repository commit failed")
		}
		if !exists {
			return PolicyCompileResult{}, model.NewError("invalid_commit", "config commit does not exist")
		}
	}
	return s.compileConfigRepoCommit(ctx, project.ID, repo.ID, targetCommit, actor.ID, meta)
}

func (s *Service) configRepository(ctx context.Context, project model.Project) (model.Repository, error) {
	if project.ConfigRepoID > 0 {
		repo, err := s.store.GetRepositoryByID(ctx, project.ConfigRepoID)
		if err != nil {
			if model.Code(err) == "not_found" {
				return model.Repository{}, model.ErrConfigRepoNotFound
			}
			return model.Repository{}, err
		}
		return repo, nil
	}
	repo, err := s.store.GetRepositoryBySlug(ctx, project.Slug, model.ConfigRepoSlug)
	if err != nil {
		if model.Code(err) == "not_found" {
			return model.Repository{}, model.ErrConfigRepoNotFound
		}
		return model.Repository{}, err
	}
	return repo, nil
}

func (s *Service) loadConfigRepoFiles(ctx context.Context, repoID int64, commitSHA string) (map[string][]byte, error) {
	repoDir := gitstore.BarePath(s.gitRoot, repoID)
	entries, err := gitstore.ListTreeFiles(ctx, repoDir, commitSHA)
	if err != nil {
		return nil, model.NewError("storage_failed", "read config repository tree failed")
	}
	files := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		content, err := s.objects.Read(ctx, entry.SHA256)
		if err != nil {
			if errors.Is(err, objstore.ErrObjectNotFound) {
				return nil, model.NewErrorWithDetails("storage_failed", "config object is missing from object storage", map[string]any{
					"path":   entry.Path,
					"sha256": entry.SHA256,
				})
			}
			return nil, model.NewError("storage_failed", "read config object failed")
		}
		files[entry.Path] = content
	}
	return files, nil
}

func (s *Service) compileConfigRepoCommit(
	ctx context.Context,
	projectID, repoID int64,
	commitSHA string,
	actorID int64,
	meta RequestMeta,
) (PolicyCompileResult, error) {
	return s.compileConfigRepoCommitAt(ctx, projectID, repoID, commitSHA, actorID, meta, time.Now().UTC())
}

func (s *Service) compileConfigRepoCommitAt(
	ctx context.Context,
	projectID, repoID int64,
	commitSHA string,
	actorID int64,
	meta RequestMeta,
	now time.Time,
) (PolicyCompileResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	files, err := s.loadConfigRepoFiles(ctx, repoID, commitSHA)
	if err != nil {
		return PolicyCompileResult{}, err
	}
	compiled, result := policypkg.Compile(files)
	if result.Valid {
		protectionDiagnostics, err := s.policyProtectionDiagnostics(ctx, projectID, compiled)
		if err != nil {
			return PolicyCompileResult{}, wrapPolicyStorageError(err)
		}
		if len(protectionDiagnostics) > 0 {
			result = policypkg.ValidationResult{
				Valid:       false,
				Diagnostics: policypkg.SortDiagnostics(protectionDiagnostics),
			}
		}
	}
	if result.Valid {
		blob, err := policypkg.MarshalCompiled(compiled)
		if err != nil {
			return PolicyCompileResult{}, model.NewError("storage_failed", "encode compiled policy failed")
		}
		if err := s.store.SaveCompiledPolicy(ctx, store.SaveCompiledPolicyParams{
			ProjectID:       projectID,
			ConfigCommitSHA: commitSHA,
			PolicyBlobJSON:  string(blob),
			ActorID:         actorID,
			Origin:          meta.Origin,
			IPAddress:       meta.IPAddress,
			Now:             now,
		}); err != nil {
			return PolicyCompileResult{}, wrapPolicyStorageError(err)
		}
		return PolicyCompileResult{
			Valid:           true,
			ConfigCommitSHA: commitSHA,
			Diagnostics:     []policypkg.Diagnostic{},
		}, nil
	}

	diagnosticsJSON, err := json.Marshal(result.Diagnostics)
	if err != nil {
		return PolicyCompileResult{}, model.NewError("storage_failed", "encode policy diagnostics failed")
	}
	if err := s.store.RecordPolicyCompileFailure(ctx, store.RecordPolicyCompileFailureParams{
		ProjectID:       projectID,
		ConfigCommitSHA: commitSHA,
		DiagnosticsJSON: string(diagnosticsJSON),
		ActorID:         actorID,
		Origin:          meta.Origin,
		IPAddress:       meta.IPAddress,
		Now:             now,
	}); err != nil {
		return PolicyCompileResult{}, wrapPolicyStorageError(err)
	}
	return PolicyCompileResult{
		Valid:           false,
		ConfigCommitSHA: commitSHA,
		Diagnostics:     result.Diagnostics,
		Degraded:        true,
	}, nil
}

func wrapPolicyStorageError(err error) error {
	if err == nil {
		return nil
	}
	var domainErr *model.Error
	if errors.As(err, &domainErr) {
		return err
	}
	return model.NewError("storage_failed", "record compiled policy failed")
}

func (s *Service) bootstrapProjectConfiguration(
	ctx context.Context,
	actor model.User,
	project model.Project,
	meta RequestMeta,
) (model.Project, error) {
	repository, err := s.store.CreateRepository(ctx, store.CreateRepositoryParams{
		ProjectSlug:              project.Slug,
		Slug:                     model.ConfigRepoSlug,
		DefaultBranch:            "main",
		Visibility:               project.Visibility,
		VisibilityFollowsProject: false,
		MaxFileBytes:             nil,
		DeleteMergedBranch:       true,
		IsConfigRepo:             true,
		ActorID:                  actor.ID,
		Origin:                   meta.Origin,
		IPAddress:                meta.IPAddress,
	}, func(repoID int64) error {
		if _, initErr := gitstore.InitBare(ctx, s.gitRoot, repoID, "main"); initErr != nil {
			return model.NewError("storage_failed", "bare git repository initialization failed")
		}
		return nil
	})
	if err != nil {
		return model.Project{}, err
	}

	defaults := serverconfig.BuiltinSettings().Defaults
	if s.serverConfig != nil {
		defaults = s.serverConfig.Settings().Defaults
	}
	askAgain := serverconfig.DefaultAskAgain
	if defaults.Project.AskAgain != nil {
		askAgain = *defaults.Project.AskAgain
	}
	files, err := policypkg.DefaultTemplateFilesWithApprovalSettings(defaults.Project.Approvals, askAgain)
	if err != nil {
		return model.Project{}, model.NewError("storage_failed", "load default policy templates failed")
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	changes := make([]model.CheckinChange, 0, len(paths))
	for _, path := range paths {
		content := files[path]
		digest := sha256.Sum256(content)
		hexDigest := hex.EncodeToString(digest[:])
		if _, err := s.objects.Put(ctx, hexDigest, bytes.NewReader(content)); err != nil {
			return model.Project{}, model.NewError("storage_failed", "store default policy template failed")
		}
		changes = append(changes, model.CheckinChange{Path: path, Action: string(model.ActionAdd), SHA256: hexDigest})
	}

	checkout, err := s.Checkout(ctx, actor, repository.ID, CheckoutInput{Scope: "file", Paths: paths}, meta)
	if err != nil {
		return model.Project{}, err
	}
	release := func() {
		_, _ = s.ReleaseLockGroup(ctx, actor, repository.ID, checkout.LockGroupID, meta)
	}
	if _, err := s.Checkin(ctx, actor, repository.ID, CheckinInput{
		BaseCommitSHA:  checkout.BaseCommitSHA,
		IdempotencyKey: "config-bootstrap-" + strconv.FormatInt(project.ID, 10) + "-" + project.Slug,
		Changes:        changes,
	}, meta); err != nil {
		release()
		return model.Project{}, err
	}
	if _, err := s.ReleaseLockGroup(ctx, actor, repository.ID, checkout.LockGroupID, meta); err != nil {
		return model.Project{}, err
	}

	updated, err := s.store.GetProjectBySlug(ctx, project.Slug)
	if err != nil {
		return model.Project{}, err
	}
	if updated.DegradedPolicy {
		return model.Project{}, model.NewError("policy_compile_failed", "default project policy compilation failed")
	}
	if _, err := s.store.GetCompiledPolicy(ctx, project.ID); err != nil {
		return model.Project{}, model.NewError("storage_failed", "compiled policy snapshot missing after bootstrap")
	}
	return updated, nil
}
