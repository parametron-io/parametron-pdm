package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/recordpkg"
	"parametron/internal/pdm/store"
)

const (
	// JobTokenTTL is the lifetime of a job-scoped runner token issued by pick.
	JobTokenTTL = 30 * time.Minute
	// engineExecutorName is the built-in Engine CLI executor identifier.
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
	Name          string             `json:"name"`
	OS            string             `json:"os"`
	EngineVersion string             `json:"engine_version"`
	Adapters      []string           `json:"adapters"`
	Capabilities  []string           `json:"capabilities,omitempty"`
	LicenseSlots  int                `json:"license_slots"`
	Scope         string             `json:"scope"`
	Protocol      *int               `json:"protocol,omitempty"`
	Version       string             `json:"version,omitempty"`
	CADVersion    string             `json:"cad_version,omitempty"`
	Check         *model.RunnerCheck `json:"check,omitempty"`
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

func sameRunnerProject(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// RegisterRunner registers or updates a runner. Active per-runner credentials
// are accepted; legacy shared-token mode remains explicitly available and
// issues/rotates a per-runner credential returned once in runner_token.
func (s *Service) RegisterRunner(ctx context.Context, runnerToken string, input RunnerRegistrationInput) (model.Runner, error) {
	if strings.TrimSpace(runnerToken) == "" {
		return model.Runner{}, model.NewError("invalid_request", "runner token is required")
	}
	if err := model.ValidateRunnerCheck(input.Check); err != nil {
		return model.Runner{}, err
	}
	now := time.Now().UTC()
	tokenHash := hashSecret(runnerToken)
	scopeProvided := strings.TrimSpace(input.Scope) != ""
	projectID, err := parseRunnerScope(input.Scope)
	if err != nil {
		return model.Runner{}, err
	}
	capabilities, err := normalizeCapabilities(input.Capabilities)
	if err != nil {
		return model.Runner{}, err
	}
	if len(capabilities) == 0 {
		capabilities = []string{"engine"}
	}
	credentialRunner, _, credentialErr := s.store.ResolveRunnerCredential(ctx, tokenHash, now)
	if credentialErr == nil {
		if strings.TrimSpace(input.Name) != "" && strings.TrimSpace(input.Name) != credentialRunner.Name {
			return model.Runner{}, model.NewError("runner_identity_mismatch", "runner name does not match credential")
		}
		if scopeProvided && !sameRunnerProject(projectID, credentialRunner.ProjectID) {
			return model.Runner{}, model.NewError("runner_scope_mismatch", "runner scope does not match credential")
		}
		runner, err := s.store.RegisterRunner(ctx, store.RegisterRunnerParams{
			Name:      credentialRunner.Name,
			ProjectID: credentialRunner.ProjectID,
			OS:        input.OS, EngineVersion: input.EngineVersion,
			Adapters: input.Adapters, Capabilities: capabilities, LicenseSlots: input.LicenseSlots,
			Protocol: input.Protocol, Version: input.Version, CADVersion: input.CADVersion, Check: input.Check,
			KeepExistingToken: true, Origin: audit.OriginRunner, Now: now,
		})
		if err != nil {
			if model.Code(err) != "" {
				return model.Runner{}, err
			}
			return model.Runner{}, model.NewError("storage_failed", "update runner registration failed")
		}
		enriched, enrichErr := s.store.EnrichRunner(ctx, runner, now)
		if enrichErr != nil {
			return model.Runner{}, model.NewError("storage_failed", "enrich runner failed")
		}
		return enriched, nil
	}
	if model.Code(credentialErr) != "not_found" {
		if model.Code(credentialErr) != "" {
			return model.Runner{}, credentialErr
		}
		return model.Runner{}, model.NewError("storage_failed", "resolve runner credential failed")
	}
	if !s.runnerLegacyTokenEnabled {
		return model.Runner{}, model.ErrInvalidRunnerToken
	}
	runner, err := s.store.RegisterRunner(ctx, store.RegisterRunnerParams{
		Name: input.Name, TokenHash: tokenHash, ProjectID: projectID,
		OS: input.OS, EngineVersion: input.EngineVersion,
		Adapters: input.Adapters, Capabilities: capabilities, LicenseSlots: input.LicenseSlots,
		Protocol: input.Protocol, Version: input.Version, CADVersion: input.CADVersion, Check: input.Check,
		KeepExistingToken: false, Origin: audit.OriginRunner, Now: now,
	})
	if err != nil {
		if model.Code(err) != "" {
			return model.Runner{}, err
		}
		return model.Runner{}, model.NewError("storage_failed", "register runner failed")
	}
	issue, err := s.issueRunnerCredential(ctx, runner.ID, "registration", "runner.credential_issued", true, 0, audit.OriginRunner, "", now)
	if err != nil {
		return model.Runner{}, err
	}
	enriched, enrichErr := s.store.EnrichRunner(ctx, runner, now)
	if enrichErr != nil {
		return model.Runner{}, model.NewError("storage_failed", "enrich runner failed")
	}
	enriched.RunnerToken = issue.Token
	return enriched, nil
}

// HeartbeatRunner authenticates the runner via per-runner credential or legacy
// token hash and updates the heartbeat/state with transition audit.
func (s *Service) HeartbeatRunner(ctx context.Context, runnerID int64, runnerToken string) (model.Runner, error) {
	return s.HeartbeatRunnerWithCheck(ctx, runnerID, runnerToken, nil)
}

// HeartbeatRunnerWithCheck authenticates the runner, updates its heartbeat,
// and optionally persists a self-check status update.
func (s *Service) HeartbeatRunnerWithCheck(ctx context.Context, runnerID int64, runnerToken string, check *model.RunnerCheck) (model.Runner, error) {
	if strings.TrimSpace(runnerToken) == "" {
		return model.Runner{}, model.NewError("invalid_request", "runner token is required")
	}
	if err := model.ValidateRunnerCheck(check); err != nil {
		return model.Runner{}, err
	}
	now := time.Now().UTC()
	auth, err := s.resolveRunnerAuth(ctx, runnerID, runnerToken, now)
	if err != nil {
		return model.Runner{}, err
	}
	var runner model.Runner
	if auth.Legacy {
		runner, err = s.store.HeartbeatRunnerWithCheck(ctx, runnerID, hashSecret(runnerToken), check, now)
	} else {
		runner, err = s.store.UpdateRunnerHeartbeatWithCheck(ctx, runnerID, check, now, audit.OriginRunner, "", fmt.Sprintf("runner:%d/credential:%d", runnerID, auth.CredentialID))
	}
	if err != nil {
		if model.Code(err) != "" {
			return model.Runner{}, err
		}
		return model.Runner{}, model.NewError("storage_failed", "update runner heartbeat failed")
	}
	enriched, enrichErr := s.store.EnrichRunner(ctx, runner, now)
	if enrichErr != nil {
		return model.Runner{}, model.NewError("storage_failed", "enrich runner failed")
	}
	return enriched, nil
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
	ID             int64               `json:"id"`
	RepoID         int64               `json:"repo_id"`
	CommitSHA      string              `json:"commit_sha"`
	WorkflowName   string              `json:"workflow_name"`
	TriggerEvent   string              `json:"trigger_event"`
	Executor       string              `json:"executor"`
	JobDefinition  model.JobDefinition `json:"job_definition"`
	JobToken       string              `json:"job_token"`
	TokenExpiresAt string              `json:"token_expires_at"`
	Workspace      PickedWorkspace     `json:"workspace"`
}

// PickResult wraps the picked job or null when no job is assignable.
type PickResult struct {
	Job *PickedJob `json:"job"`
}

// PickJob assigns one eligible queued job to the runner, enforcing scope,
// engine version, adapter capability, and license-slot limits, and issues a
// short-lived job-scoped token.
func (s *Service) PickJob(ctx context.Context, runnerID int64, runnerToken string, meta RequestMeta) (PickResult, error) {
	auth, err := s.resolveRunnerAuth(ctx, runnerID, runnerToken, time.Now().UTC())
	if err != nil {
		return PickResult{}, err
	}
	runner := auth.Runner
	if runner.Status == model.RunnerStatusRevoked {
		return PickResult{}, model.ErrRunnerRevoked
	}
	if runner.Status != model.RunnerStatusOnline {
		return PickResult{}, model.ErrRunnerNotOnline
	}
	if runner.Protocol != nil && *runner.Protocol != model.RunnerProtocolVersion {
		return PickResult{Job: nil}, nil
	}
	if runner.Check != nil && (runner.Check.Status == model.RunnerCheckPending || runner.Check.Status == model.RunnerCheckFailed) {
		return PickResult{Job: nil}, nil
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
	runnerCapabilities := make(map[string]struct{}, len(runner.Capabilities))
	for _, capability := range runner.Capabilities {
		runnerCapabilities[capability] = struct{}{}
	}

	for _, job := range jobs {
		executorName := strings.TrimSpace(job.Executor)
		if executorName == "" {
			executorName = "engine"
		}
		if executorName != "engine" && executorName != "shell" && executorName != "container" {
			continue
		}
		requiredCapabilities := append([]string{executorName}, job.RequiredCapabilities...)
		if !hasAllAdapters(runnerCapabilities, requiredCapabilities) {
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
		tokenExpires := now.Add(s.effectiveJobLease())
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
		definition := model.JobDefinition{Executor: executorName}
		if assigned.JobDefinition != nil {
			definition = *assigned.JobDefinition
		}
		if definition.Executor == "" {
			definition.Executor = executorName
		}
		return PickResult{Job: &PickedJob{
			ID:             assigned.ID,
			RepoID:         assigned.RepoID,
			CommitSHA:      assigned.CommitSHA,
			WorkflowName:   assigned.WorkflowName,
			TriggerEvent:   assigned.TriggerEvent,
			Executor:       executorName,
			JobDefinition:  definition,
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
	uploadURL, expiresAt, err := s.signedObjectPutURL(digest, sizeBytes, now)
	if err != nil {
		return UploadTarget{}, model.NewError("storage_failed", "artifact upload URL signing failed")
	}
	return UploadTarget{
		SHA256:         digest,
		SizeBytes:      sizeBytes,
		UploadURL:      uploadURL,
		ExpiresAt:      expiresAt.UTC().Format(time.RFC3339),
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
		if status == model.JobFailed {
			s.enqueueServerWebhookJobFailed(ctx, job.ID, time.Now().UTC())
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
	JobDefinition         string   `json:"job_definition,omitempty"`
	RequiredEngineVersion string   `json:"required_engine_version"`
	RequiredAdapters      []string `json:"required_adapters"`
	RequiredCapabilities  []string `json:"required_capabilities,omitempty"`
}

// CreateJob enqueues a job for a repository commit from the compiled job
// template (engine legacy ad-hoc or repository-declared shell/container jobs).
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
	compiled, err := s.loadCompiledPolicy(ctx, repo.ProjectID)
	if err != nil {
		return model.Job{}, wrapPolicyStorageError(err)
	}
	definition, executor, requiredCapabilities, requiredEngineVersion, requiredAdapters, err := resolveCreateJobDefinition(&compiled, input)
	if err != nil {
		return model.Job{}, err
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
	return s.store.CreateJob(ctx, store.CreateJobParams{
		RepoID:                repo.ID,
		CommitSHA:             commitSHA,
		Branch:                branch,
		TriggerEvent:          triggerEvent,
		WorkflowName:          executor,
		Executor:              executor,
		RequiredEngineVersion: requiredEngineVersion,
		RequiredAdapters:      requiredAdapters,
		RequiredCapabilities:  requiredCapabilities,
		JobDefinition:         &definition,
		ActorID:               actor.ID,
		Origin:                meta.Origin,
		IPAddress:             meta.IPAddress,
	})
}

var jobCapabilityPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

func normalizeCapabilities(capabilities []string) ([]string, error) {
	seen := map[string]struct{}{}
	normalized := make([]string, 0, len(capabilities))
	for _, capability := range capabilities {
		trimmed := strings.TrimSpace(capability)
		if trimmed == "" {
			continue
		}
		if len(trimmed) > 64 || !jobCapabilityPattern.MatchString(trimmed) {
			return nil, model.NewErrorWithDetails("invalid_capabilities", "capability must match ^[a-z0-9]+(?:-[a-z0-9]+)*$", map[string]any{"capability": trimmed})
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		normalized = append(normalized, trimmed)
	}
	sort.Strings(normalized)
	return normalized, nil
}

func withExecutorCapability(capabilities []string, executor string) []string {
	found := false
	for _, capability := range capabilities {
		if capability == executor {
			found = true
			break
		}
	}
	if !found {
		capabilities = append(capabilities, executor)
	}
	sort.Strings(capabilities)
	return capabilities
}

func templateEntryExecutor(entry policypkg.JobTemplateEntry) string {
	if executor := strings.TrimSpace(entry.Executor); executor != "" {
		return executor
	}
	return strings.TrimSpace(entry.Workflow)
}

func definitionFromTemplate(entry policypkg.JobTemplateEntry) model.JobDefinition {
	definition := model.JobDefinition{
		Name: entry.Name, Executor: templateEntryExecutor(entry),
		WorkingDirectory: entry.WorkingDirectory, Script: entry.Script, Image: entry.Image,
		TimeoutSeconds: entry.TimeoutSeconds,
	}
	if len(entry.Command) > 0 {
		definition.Command = append([]string{}, entry.Command...)
	}
	if len(entry.Environment) > 0 {
		definition.Environment = make(map[string]string, len(entry.Environment))
		for key, value := range entry.Environment {
			definition.Environment[key] = value
		}
	}
	if len(entry.Artifacts) > 0 {
		definition.Artifacts = append([]string{}, entry.Artifacts...)
	}
	return definition
}

func resolveCreateJobDefinition(compiled *policypkg.CompiledPolicy, input CreateJobInput) (model.JobDefinition, string, []string, string, []string, error) {
	requestedWorkflow := strings.TrimSpace(input.WorkflowName)
	definitionName := strings.TrimSpace(input.JobDefinition)
	var selected *policypkg.JobTemplateEntry
	if definitionName != "" {
		for i := range compiled.Templates.CI.Jobs {
			if compiled.Templates.CI.Jobs[i].Name == definitionName {
				selected = &compiled.Templates.CI.Jobs[i]
				break
			}
		}
		if selected == nil {
			return model.JobDefinition{}, "", nil, "", nil, model.ErrInvalidJobDefinition
		}
	} else if requestedWorkflow == "" || requestedWorkflow == "engine" {
		// Backward-compatible ad-hoc engine job when no repository definition is named.
		capabilities, err := normalizeCapabilities(input.RequiredCapabilities)
		if err != nil {
			return model.JobDefinition{}, "", nil, "", nil, err
		}
		capabilities = withExecutorCapability(capabilities, "engine")
		definition := model.JobDefinition{Name: "engine", Executor: "engine"}
		return definition, "engine", capabilities, strings.TrimSpace(input.RequiredEngineVersion), normalizeAdapters(input.RequiredAdapters), nil
	} else {
		for i := range compiled.Templates.CI.Jobs {
			if compiled.Templates.CI.Jobs[i].Name == requestedWorkflow {
				selected = &compiled.Templates.CI.Jobs[i]
				break
			}
		}
		if selected == nil {
			matches := make([]*policypkg.JobTemplateEntry, 0)
			for i := range compiled.Templates.CI.Jobs {
				if templateEntryExecutor(compiled.Templates.CI.Jobs[i]) == requestedWorkflow {
					matches = append(matches, &compiled.Templates.CI.Jobs[i])
				}
			}
			switch len(matches) {
			case 0:
				return model.JobDefinition{}, "", nil, "", nil, model.ErrUnsupportedWorkflow
			case 1:
				selected = matches[0]
			default:
				return model.JobDefinition{}, "", nil, "", nil, model.NewErrorWithDetails("invalid_job_definition", "multiple job definitions match workflow; specify job_definition explicitly", map[string]any{"workflow_name": requestedWorkflow})
			}
		}
	}
	executor := templateEntryExecutor(*selected)
	if executor != "engine" && executor != "shell" && executor != "container" {
		return model.JobDefinition{}, "", nil, "", nil, model.ErrInvalidJobDefinition
	}
	capabilityInput := append([]string{}, selected.RequiredCapabilities...)
	capabilityInput = append(capabilityInput, input.RequiredCapabilities...)
	capabilities, err := normalizeCapabilities(capabilityInput)
	if err != nil {
		return model.JobDefinition{}, "", nil, "", nil, err
	}
	capabilities = withExecutorCapability(capabilities, executor)
	requiredEngineVersion := strings.TrimSpace(input.RequiredEngineVersion)
	if requiredEngineVersion == "" {
		requiredEngineVersion = selected.RequiredEngineVersion
	}
	requiredAdapters := normalizeAdapters(input.RequiredAdapters)
	if len(requiredAdapters) == 0 {
		requiredAdapters = normalizeAdapters(selected.RequiredAdapters)
	}
	return definitionFromTemplate(*selected), executor, capabilities, requiredEngineVersion, requiredAdapters, nil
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
