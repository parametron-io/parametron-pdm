package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/recordpkg"
	"parametron/internal/pdm/store"
)

const (
	// JobTokenTTL is the lifetime of a job-scoped runner token issued by pick.
	JobTokenTTL = 30 * time.Minute
	// engineExecutorName is the only Phase 1 built-in runner executor.
	engineExecutorName = "engine"
)

func hashSecret(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newOpaqueToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// RunnerRegistrationInput is the registration payload of a runner worker.
type RunnerRegistrationInput struct {
	Name          string   `json:"name"`
	OS            string   `json:"os"`
	EngineVersion string   `json:"engine_version"`
	Adapters      []string `json:"adapters"`
	LicenseSlots  int      `json:"license_slots"`
	Scope         string   `json:"scope"`
}

func parseRunnerScope(scope string) (*int64, error) {
	trimmed := strings.TrimSpace(scope)
	if trimmed == "" || trimmed == "global" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, "project:") {
		raw := strings.TrimPrefix(trimmed, "project:")
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			return nil, model.NewError("invalid_scope", "scope must be global or project:<id>")
		}
		return &id, nil
	}
	return nil, model.NewError("invalid_scope", "scope must be global or project:<id>")
}

// RegisterRunner upserts the runner registration keyed by runner token hash.
func (s *Service) RegisterRunner(ctx context.Context, runnerToken string, input RunnerRegistrationInput) (model.Runner, error) {
	if strings.TrimSpace(runnerToken) == "" {
		return model.Runner{}, model.NewError("invalid_request", "runner token is required")
	}
	projectID, err := parseRunnerScope(input.Scope)
	if err != nil {
		return model.Runner{}, err
	}
	return s.store.RegisterRunner(ctx, store.RegisterRunnerParams{
		Name:          input.Name,
		TokenHash:     hashSecret(runnerToken),
		ProjectID:     projectID,
		OS:            input.OS,
		EngineVersion: input.EngineVersion,
		Adapters:      input.Adapters,
		LicenseSlots:  input.LicenseSlots,
		Now:           time.Now().UTC(),
	})
}

// HeartbeatRunner validates the runner token and updates the heartbeat.
func (s *Service) HeartbeatRunner(ctx context.Context, runnerID int64, runnerToken string) (model.Runner, error) {
	if strings.TrimSpace(runnerToken) == "" {
		return model.Runner{}, model.NewError("invalid_request", "runner token is required")
	}
	return s.store.HeartbeatRunner(ctx, runnerID, hashSecret(runnerToken), time.Now().UTC())
}

// WorkspaceFile describes one file to materialize into a job workspace.
type WorkspaceFile struct {
	Path        string `json:"path"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	DownloadURL string `json:"download_url"`
}

// PickedWorkspace describes the commit tree materialized for one job.
type PickedWorkspace struct {
	BaseCommitSHA string          `json:"base_commit_sha"`
	Files         []WorkspaceFile `json:"files"`
}

// PickedJob is the work assignment returned by tasks/pick.
type PickedJob struct {
	ID             int64           `json:"id"`
	RepoID         int64           `json:"repo_id"`
	CommitSHA      string          `json:"commit_sha"`
	WorkflowName   string          `json:"workflow_name"`
	TriggerEvent   string          `json:"trigger_event"`
	Executor       string          `json:"executor"`
	JobToken       string          `json:"job_token"`
	TokenExpiresAt string          `json:"token_expires_at"`
	Workspace      PickedWorkspace `json:"workspace"`
}

// PickResult wraps the picked job or null when no job is assignable.
type PickResult struct {
	Job *PickedJob `json:"job"`
}

// PickJob assigns one eligible queued job to the runner, enforcing scope,
// engine version, adapter capability, and license-slot limits, and issues a
// short-lived job-scoped token.
func (s *Service) PickJob(ctx context.Context, runnerID int64, runnerToken string, meta RequestMeta) (PickResult, error) {
	runner, err := s.store.GetRunner(ctx, runnerID)
	if err != nil {
		return PickResult{}, err
	}
	if runner.TokenHash != hashSecret(runnerToken) {
		return PickResult{}, model.ErrForbidden
	}

	select {
	case s.pickSemaphore <- struct{}{}:
		defer func() { <-s.pickSemaphore }()
	case <-ctx.Done():
		return PickResult{}, ctx.Err()
	}

	running, err := s.store.CountRunningJobsByRunner(ctx, runner.ID)
	if err != nil {
		return PickResult{}, model.NewError("storage_failed", "count runner jobs failed")
	}
	if running >= runner.LicenseSlots {
		return PickResult{Job: nil}, nil
	}

	jobs, err := s.store.ListQueuedJobs(ctx)
	if err != nil {
		return PickResult{}, model.NewError("storage_failed", "list queued jobs failed")
	}
	runnerAdapters := make(map[string]struct{}, len(runner.Adapters))
	for _, adapter := range runner.Adapters {
		runnerAdapters[adapter] = struct{}{}
	}

	for _, job := range jobs {
		if job.WorkflowName != "engine" {
			continue
		}
		repo, err := s.store.GetRepositoryByID(ctx, job.RepoID)
		if err != nil {
			if model.Code(err) == "not_found" {
				continue
			}
			return PickResult{}, err
		}
		if runner.ProjectID != nil && repo.ProjectID != *runner.ProjectID {
			continue
		}
		if job.RequiredEngineVersion != "" && runner.EngineVersion != job.RequiredEngineVersion {
			continue
		}
		if !hasAllAdapters(runnerAdapters, job.RequiredAdapters) {
			continue
		}

		repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
		treeFiles, err := gitstore.ListTreeFiles(ctx, repoDir, job.CommitSHA)
		if err != nil {
			return PickResult{}, model.NewErrorWithDetails("storage_failed", "read job commit tree failed", map[string]any{"job_id": job.ID})
		}
		now := time.Now().UTC()
		files := make([]WorkspaceFile, 0, len(treeFiles))
		for _, file := range treeFiles {
			if _, err := s.objects.Stat(ctx, file.SHA256); err != nil {
				if errors.Is(err, objstore.ErrObjectNotFound) {
					return PickResult{}, model.NewErrorWithDetails("storage_failed", "job workspace object is missing from object storage", map[string]any{
						"job_id": job.ID, "path": file.Path, "sha256": file.SHA256,
					})
				}
				return PickResult{}, model.NewError("storage_failed", "object storage stat failed")
			}
			files = append(files, WorkspaceFile{
				Path:        file.Path,
				SHA256:      file.SHA256,
				SizeBytes:   file.SizeBytes,
				DownloadURL: s.presignedGetURL(file.SHA256, now),
			})
		}

		jobToken, err := newOpaqueToken()
		if err != nil {
			return PickResult{}, model.NewError("storage_failed", "generate job token failed")
		}
		tokenExpires := now.Add(JobTokenTTL)
		assigned, err := s.store.AssignJobToRunner(ctx, store.AssignJobParams{
			JobID:          job.ID,
			RunnerID:       runner.ID,
			JobTokenHash:   hashSecret(jobToken),
			TokenExpiresAt: tokenExpires,
			Origin:         audit.OriginRunner,
			IPAddress:      meta.IPAddress,
			Now:            now,
		})
		if err != nil {
			if model.Code(err) == "invalid_job_state" || model.Code(err) == "not_found" {
				continue
			}
			return PickResult{}, err
		}
		return PickResult{Job: &PickedJob{
			ID:             assigned.ID,
			RepoID:         assigned.RepoID,
			CommitSHA:      assigned.CommitSHA,
			WorkflowName:   assigned.WorkflowName,
			TriggerEvent:   assigned.TriggerEvent,
			Executor:       engineExecutorName,
			JobToken:       jobToken,
			TokenExpiresAt: tokenExpires.UTC().Format(time.RFC3339Nano),
			Workspace: PickedWorkspace{
				BaseCommitSHA: assigned.CommitSHA,
				Files:         files,
			},
		}}, nil
	}

	return PickResult{Job: nil}, nil
}

func hasAllAdapters(runnerAdapters map[string]struct{}, required []string) bool {
	for _, adapter := range required {
		if _, ok := runnerAdapters[adapter]; !ok {
			return false
		}
	}
	return true
}

// CreateRunnerArtifactUploadTarget validates a job-scoped token and returns a
// presigned PUT target for uploading a job artifact.
func (s *Service) CreateRunnerArtifactUploadTarget(
	ctx context.Context,
	jobID int64,
	jobToken string,
	digest string,
	sizeBytes int64,
) (UploadTarget, error) {
	if err := model.ValidateSHA256(digest); err != nil {
		return UploadTarget{}, err
	}
	if sizeBytes < 0 {
		return UploadTarget{}, model.NewError("invalid_request", "size_bytes must not be negative")
	}
	runnerID, job, err := s.store.ResolveJobToken(ctx, jobID, hashSecret(jobToken), time.Now().UTC())
	if err != nil {
		return UploadTarget{}, err
	}
	if job.Status != model.JobRunning {
		return UploadTarget{}, model.ErrInvalidJobState
	}

	now := time.Now().UTC()
	alreadyPresent := false
	info, err := s.objects.Stat(ctx, digest)
	switch {
	case err == nil:
		if info.SizeBytes != sizeBytes {
			return UploadTarget{}, model.NewErrorWithDetails("object_conflict", "existing object size does not match requested size", map[string]any{
				"sha256":            digest,
				"existingSizeBytes": info.SizeBytes,
			})
		}
		alreadyPresent = true
	case errors.Is(err, objstore.ErrObjectNotFound):
	default:
		return UploadTarget{}, model.NewError("storage_failed", "object storage stat failed")
	}

	repo, err := s.store.GetRepositoryByID(ctx, job.RepoID)
	if err != nil {
		return UploadTarget{}, model.NewError("storage_failed", "load job repository failed")
	}
	if err := s.store.ReserveProjectQuota(ctx, store.ReserveProjectQuotaParams{
		ProjectID: repo.ProjectID, RepoID: repo.ID,
		Objects:   []store.QuotaObject{{SHA256: digest, SizeBytes: sizeBytes}},
		OwnerKind: "artifact", OwnerKey: fmt.Sprintf("artifact-job:%d", job.ID),
		ActorCredential: fmt.Sprintf("runner:%d", runnerID), Origin: audit.OriginRunner,
		Operation: "artifact_upload_target", Now: now,
	}); err != nil {
		return UploadTarget{}, wrapQuotaStorageError(err)
	}
	expires, signature := s.presigner.Sign("PUT", digest, now)
	return UploadTarget{
		SHA256:         digest,
		SizeBytes:      sizeBytes,
		UploadURL:      fmt.Sprintf("/api/v1/objects/%s?expires=%d&signature=%s", digest, expires, signature),
		ExpiresAt:      time.Unix(expires, 0).UTC().Format(time.RFC3339),
		AlreadyPresent: alreadyPresent,
	}, nil
}

// JobCompletionArtifact describes one artifact reported by a runner.
type JobCompletionArtifact struct {
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
}

// JobCompletionInput is the completion payload from a runner.
type JobCompletionInput struct {
	Status           string                     `json:"status"`
	ExitCode         int                        `json:"exit_code"`
	Failure          *model.JobFailure          `json:"failure,omitempty"`
	NormalizedRecord json.RawMessage            `json:"normalized_record,omitempty"`
	Artifacts        []JobCompletionArtifact    `json:"artifacts,omitempty"`
	RecordPackage    *model.RecordPackageUpload `json:"record_package,omitempty"`
}

// CompleteRunnerJob validates the job token and artifacts, transitions the job
// to its terminal state, stores artifacts and normalized record, and records
// the job.completed audit event.
func (s *Service) CompleteRunnerJob(
	ctx context.Context,
	jobID int64,
	jobToken string,
	input JobCompletionInput,
	meta RequestMeta,
) (model.Job, error) {
	runnerID, job, err := s.store.ResolveJobToken(ctx, jobID, hashSecret(jobToken), time.Now().UTC())
	if err != nil {
		return model.Job{}, err
	}
	if job.Status != model.JobRunning {
		return model.Job{}, model.ErrInvalidJobState
	}
	status := model.JobStatus(input.Status)
	switch status {
	case model.JobPassed, model.JobFailed, model.JobCanceled:
	default:
		return model.Job{}, model.NewError("invalid_job_status", "completion status must be passed, failed, or canceled")
	}
	if status == model.JobPassed && input.Failure != nil {
		return model.Job{}, model.NewError("invalid_request", "passed jobs must not carry failure details")
	}
	if status == model.JobPassed && input.ExitCode != 0 {
		return model.Job{}, model.NewError("invalid_request", "passed jobs require exit_code 0")
	}
	if len(input.NormalizedRecord) > 0 && !json.Valid(input.NormalizedRecord) {
		return model.Job{}, model.NewError("invalid_request", "normalized_record must be valid JSON")
	}

	artifacts := make([]store.CompleteJobArtifact, 0, len(input.Artifacts))
	seen := make(map[string]struct{}, len(input.Artifacts))
	for _, artifact := range input.Artifacts {
		if strings.TrimSpace(artifact.Name) == "" || strings.TrimSpace(artifact.ContentType) == "" {
			return model.Job{}, model.NewError("invalid_artifact", "artifact name and content_type are required")
		}
		if _, ok := seen[artifact.Name]; ok {
			return model.Job{}, model.NewError("invalid_artifact", "duplicate artifact name")
		}
		seen[artifact.Name] = struct{}{}
		if err := model.ValidateSHA256(artifact.SHA256); err != nil {
			return model.Job{}, err
		}
		if artifact.SizeBytes < 0 {
			return model.Job{}, model.NewError("invalid_artifact", "artifact size_bytes must not be negative")
		}
		info, err := s.objects.Stat(ctx, artifact.SHA256)
		if err != nil {
			if errors.Is(err, objstore.ErrObjectNotFound) {
				return model.Job{}, model.NewErrorWithDetails("missing_object", "artifact object is not in object storage", map[string]any{
					"name": artifact.Name, "sha256": artifact.SHA256,
				})
			}
			return model.Job{}, model.NewError("storage_failed", "object storage stat failed")
		}
		if info.SizeBytes != artifact.SizeBytes {
			return model.Job{}, model.NewErrorWithDetails("object_conflict", "artifact object size does not match declared size", map[string]any{
				"name": artifact.Name, "sha256": artifact.SHA256,
			})
		}
		artifacts = append(artifacts, store.CompleteJobArtifact{
			Name:        artifact.Name,
			ContentType: artifact.ContentType,
			SizeBytes:   artifact.SizeBytes,
			SHA256:      artifact.SHA256,
			StorageKey:  artifact.SHA256[:2] + "/" + artifact.SHA256,
		})
	}

	var validatedPackage *recordpkg.Package
	if input.RecordPackage != nil {
		validatedPackage, err = s.validateRecordPackageUpload(ctx, job, runnerID, input.RecordPackage, meta, time.Now().UTC())
		if err != nil {
			return model.Job{}, err
		}
	}
	exitCode := input.ExitCode
	if err := s.store.CompleteJob(ctx, store.CompleteJobParams{
		JobID:            job.ID,
		RunnerID:         runnerID,
		Status:           status,
		ExitCode:         &exitCode,
		Failure:          input.Failure,
		NormalizedRecord: input.NormalizedRecord,
		Artifacts:        artifacts,
		RecordPackage:    validatedPackage,
		Origin:           audit.OriginRunner,
		IPAddress:        meta.IPAddress,
		Now:              time.Now().UTC(),
	}); err != nil {
		return model.Job{}, err
	}
	s.processJobCIWorkflow(ctx, job, meta)
	repo, repoErr := s.store.GetRepositoryByID(ctx, job.RepoID)
	if repoErr == nil {
		eventType := ""
		switch status {
		case model.JobPassed:
			eventType = "ci.passed"
		case model.JobFailed, model.JobCanceled:
			eventType = "ci.failed"
		}
		if eventType != "" {
			now := time.Now().UTC()
			s.enqueueNotificationBestEffort(ctx, NotificationEvent{
				ProjectID: repo.ProjectID, RepoID: repo.ID,
				EventType: eventType, TargetType: "job", TargetID: strconv.FormatInt(job.ID, 10),
				Summary: fmt.Sprintf("CI %s for job #%d", status, job.ID),
				Diff: map[string]any{
					"status": string(status), "job_id": job.ID, "commit_sha": job.CommitSHA,
				},
			}, now)
		}
	}
	return s.getJob(ctx, job.ID)
}

// GetJob returns one job with its artifacts when the actor may read the repo.
func (s *Service) GetJob(ctx context.Context, actor model.User, jobID int64) (model.Job, error) {
	job, err := s.store.GetJob(ctx, jobID)
	if err != nil {
		return model.Job{}, err
	}
	repo, err := s.store.GetRepositoryByID(ctx, job.RepoID)
	if err != nil {
		return model.Job{}, err
	}
	decision, err := s.repoAccessDecisionForRepo(ctx, actor, repo)
	if err != nil {
		return model.Job{}, err
	}
	if !decision.allows(PermissionRepoRead) {
		return model.Job{}, model.ErrForbidden
	}
	return s.getJob(ctx, jobID)
}

func (s *Service) getJob(ctx context.Context, jobID int64) (model.Job, error) {
	job, err := s.store.GetJob(ctx, jobID)
	if err != nil {
		return model.Job{}, err
	}
	artifacts, err := s.store.ListArtifactsByJob(ctx, jobID)
	if err != nil {
		return model.Job{}, model.NewError("storage_failed", "load job artifacts failed")
	}
	job.Artifacts = artifacts
	if pkg, err := s.store.GetRecordPackageByJob(ctx, job.ID); err == nil {
		id := pkg.ID
		job.RecordPackageID = &id
	} else if model.Code(err) != "record_package_not_found" {
		return model.Job{}, model.NewError("storage_failed", "load job record package failed")
	}
	return job, nil
}

// ListProjectAuditEvents returns project and repository audit events for the
// project slug in ascending id order. Requires policy:admin.
func (s *Service) ListProjectAuditEvents(ctx context.Context, actor model.User, projectSlug, action string) ([]model.AuditEvent, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return nil, err
	}
	if !access.Visible || !access.allows(PermissionPolicyAdmin) {
		return nil, model.ErrForbidden
	}
	return s.store.ListProjectAuditEvents(ctx, project.ID, strings.TrimSpace(action))
}

// CreateJobInput is the API input for triggering a repository job.
type CreateJobInput struct {
	Branch                string   `json:"branch,omitempty"`
	CommitSHA             string   `json:"commit_sha"`
	TriggerEvent          string   `json:"trigger_event"`
	WorkflowName          string   `json:"workflow_name"`
	RequiredEngineVersion string   `json:"required_engine_version"`
	RequiredAdapters      []string `json:"required_adapters"`
}

// CreateJob enqueues a job for a repository commit. Only the Phase 1 engine
// workflow is supported.
func (s *Service) CreateJob(
	ctx context.Context,
	actor model.User,
	repoID int64,
	input CreateJobInput,
	meta RequestMeta,
) (model.Job, error) {
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return model.Job{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, repo, PermissionRepoWrite); err != nil {
		return model.Job{}, err
	}
	requestedBranch := strings.TrimSpace(input.Branch)
	branch := strings.TrimSpace(requestedBranch)
	if branch == "" {
		branch = repo.DefaultBranch
	} else if err := model.ValidateBranchName(branch); err != nil {
		return model.Job{}, err
	}
	workflowName := strings.TrimSpace(input.WorkflowName)
	if workflowName == "" {
		workflowName = "engine"
	}
	if workflowName != "engine" {
		return model.Job{}, model.ErrUnsupportedWorkflow
	}

	commitSHA := strings.TrimSpace(input.CommitSHA)
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	if requestedBranch != "" {
		head, exists, err := gitstore.Head(ctx, repoDir, requestedBranch)
		if err != nil {
			return model.Job{}, model.NewError("storage_failed", "read branch head failed")
		}
		if !exists {
			return model.Job{}, model.ErrBranchNotFound
		}
		if commitSHA == "" {
			commitSHA = head
		}
	}
	if commitSHA == "" {
		head, exists, err := gitstore.Head(ctx, repoDir, branch)
		if err != nil {
			return model.Job{}, model.NewError("storage_failed", "read repository head failed")
		}
		if !exists {
			return model.Job{}, model.NewError("invalid_commit", "repository has no commit to run")
		}
		commitSHA = head
	} else {
		if !baseCommitPattern.MatchString(commitSHA) {
			return model.Job{}, model.NewError("invalid_commit", "commit_sha must be a full commit object id")
		}
		exists, err := gitstore.CommitExists(ctx, repoDir, commitSHA)
		if err != nil {
			return model.Job{}, model.NewError("storage_failed", "check commit failed")
		}
		if !exists {
			return model.Job{}, model.NewError("invalid_commit", "commit does not exist in repository")
		}
	}

	triggerEvent := strings.TrimSpace(input.TriggerEvent)
	if triggerEvent == "" {
		triggerEvent = "manual"
	}
	requiredAdapters := normalizeAdapters(input.RequiredAdapters)
	return s.store.CreateJob(ctx, store.CreateJobParams{
		RepoID:                repo.ID,
		CommitSHA:             commitSHA,
		Branch:                branch,
		TriggerEvent:          triggerEvent,
		WorkflowName:          workflowName,
		RequiredEngineVersion: strings.TrimSpace(input.RequiredEngineVersion),
		RequiredAdapters:      requiredAdapters,
		ActorID:               actor.ID,
		Origin:                meta.Origin,
		IPAddress:             meta.IPAddress,
	})
}

func normalizeAdapters(adapters []string) []string {
	seen := make(map[string]struct{}, len(adapters))
	normalized := make([]string, 0, len(adapters))
	for _, adapter := range adapters {
		trimmed := strings.TrimSpace(adapter)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		normalized = append(normalized, trimmed)
	}
	sort.Strings(normalized)
	return normalized
}
