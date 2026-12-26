package service_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func genericJobTemplateConfig() []byte {
	return []byte(`apiVersion: parametron.pdm/v1
kind: JobTemplate
jobs:
  - name: default
    workflow: engine
    required_engine_version: ""
    required_adapters: [freecad]
  - name: shell-lint
    workflow: shell
    working_directory: src
    script: |
      echo lint
    environment:
      LINT_MODE: strict
    artifacts:
      - out/lint.txt
    required_capabilities: [shell-lint]
    timeout_seconds: 120
  - name: container-build
    workflow: container
    image: ghcr.io/example/build:1.0
    command: ["/bin/sh", "-c", "echo build"]
    artifacts: ["out/build.txt"]
    required_capabilities: [container-build]
`)
}

func TestGenericJobDefinitionsCapabilitiesEligibilityAndQuotaAudit(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	project, err := fx.service.GetProject(ctx, fx.user, "project-a")
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	commit := seedRepoFiles(t, fx, repo.ID, "generic-seed", map[string][]byte{
		"prm.project.json": []byte(`{"version":"1.0"}`),
		"src/input.txt":    []byte("input\n"),
	})
	_ = updateConfigFile(t, fx, fx.user, project.ConfigRepoID, "templates/ci.yaml", genericJobTemplateConfig(), "generic-job-template")

	// Named shell definition persists deterministic requirements/definition.
	shellJob, err := fx.service.CreateJob(ctx, fx.user, repo.ID, service.CreateJobInput{
		CommitSHA: commit, JobDefinition: "shell-lint",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateJob shell-lint: %v", err)
	}
	if shellJob.Executor != "shell" || shellJob.WorkflowName != "shell" ||
		!containsString(shellJob.RequiredCapabilities, "shell") || !containsString(shellJob.RequiredCapabilities, "shell-lint") ||
		shellJob.JobDefinition == nil || shellJob.JobDefinition.Name != "shell-lint" ||
		shellJob.JobDefinition.WorkingDirectory != "src" || shellJob.JobDefinition.Environment["LINT_MODE"] != "strict" ||
		shellJob.JobDefinition.TimeoutSeconds != 120 || len(shellJob.JobDefinition.Artifacts) != 1 {
		t.Fatalf("unexpected shell job: %+v definition=%+v", shellJob, shellJob.JobDefinition)
	}
	var queueAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'job.queued' AND id = (SELECT MAX(id) FROM audit_events WHERE action = 'job.queued')`).Scan(&queueAudit); err != nil {
		t.Fatalf("load job.queued audit: %v", err)
	}
	if !strings.Contains(queueAudit, `"executor":"shell"`) || !strings.Contains(queueAudit, `"jobDefinition":"shell-lint"`) ||
		!strings.Contains(queueAudit, `"requiredCapabilities":["shell","shell-lint"]`) {
		t.Fatalf("unexpected job.queued audit: %s", queueAudit)
	}

	// Job definition resolution by name, unique executor workflow, default resolution, and errors.
	containerJob, err := fx.service.CreateJob(ctx, fx.user, repo.ID, service.CreateJobInput{
		CommitSHA: commit, WorkflowName: "container-build",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateJob container by name: %v", err)
	}
	if containerJob.Executor != "container" || containerJob.JobDefinition == nil ||
		containerJob.JobDefinition.Image != "ghcr.io/example/build:1.0" ||
		!containsString(containerJob.RequiredCapabilities, "container") ||
		!containsString(containerJob.RequiredCapabilities, "container-build") {
		t.Fatalf("unexpected container job: %+v definition=%+v", containerJob, containerJob.JobDefinition)
	}
	byExecutor, err := fx.service.CreateJob(ctx, fx.user, repo.ID, service.CreateJobInput{
		CommitSHA: commit, WorkflowName: "container",
	}, apiMeta())
	if err != nil || byExecutor.Executor != "container" || byExecutor.JobDefinition.Name != "container-build" {
		t.Fatalf("CreateJob container by executor = %+v err=%v", byExecutor, err)
	}
	if _, err := fx.service.CreateJob(ctx, fx.user, repo.ID, service.CreateJobInput{
		CommitSHA: commit, JobDefinition: "missing",
	}, apiMeta()); model.Code(err) != "invalid_job_definition" {
		t.Fatalf("missing definition code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateJob(ctx, fx.user, repo.ID, service.CreateJobInput{
		CommitSHA: commit, WorkflowName: "missing",
	}, apiMeta()); model.Code(err) != "unsupported_workflow" {
		t.Fatalf("missing workflow code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateJob(ctx, fx.user, repo.ID, service.CreateJobInput{
		CommitSHA: commit, JobDefinition: "shell-lint", RequiredCapabilities: []string{"Bad Cap"},
	}, apiMeta()); model.Code(err) != "invalid_capabilities" {
		t.Fatalf("invalid capabilities code = %q", model.Code(err))
	}

	// Eligibility: shell job requires executor + extra capability; engine-only,
	// missing extra capability, wrong scope, and container-only runners are skipped.
	engineRunner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-engine", OS: "linux", EngineVersion: "1.0", Adapters: []string{"freecad"},
		Capabilities: []string{"engine"}, LicenseSlots: 1, Scope: "global",
	})
	if got, err := fx.service.PickJob(ctx, engineRunner.ID, "runner-token", apiMeta()); err != nil || got.Job != nil {
		t.Fatalf("engine runner must not pick shell/container jobs: %+v err=%v", got, err)
	}
	engineDef, err := fx.service.CreateJob(ctx, fx.user, repo.ID, service.CreateJobInput{
		CommitSHA: commit, JobDefinition: "default",
	}, apiMeta())
	if err != nil || engineDef.Executor != "engine" || !containsString(engineDef.RequiredAdapters, "freecad") ||
		!containsString(engineDef.RequiredCapabilities, "engine") {
		t.Fatalf("CreateJob default definition = %+v err=%v", engineDef, err)
	}
	if got, err := fx.service.PickJob(ctx, engineRunner.ID, "runner-token", apiMeta()); err != nil || got.Job == nil || got.Job.ID != engineDef.ID || got.Job.Executor != "engine" {
		t.Fatalf("engine runner should pick engine definition job: %+v err=%v", got, err)
	}
	shellOnlyRunner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-shell-only", OS: "linux", EngineVersion: "1.0",
		Capabilities: []string{"shell"}, LicenseSlots: 1, Scope: "global",
	})
	if got, err := fx.service.PickJob(ctx, shellOnlyRunner.ID, "runner-token", apiMeta()); err != nil || got.Job != nil {
		t.Fatalf("runner missing shell-lint capability must not pick: %+v err=%v", got, err)
	}
	projectB, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "project-b", Name: "Project B"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject B: %v", err)
	}
	scopedRunner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-shell-scoped", OS: "linux", EngineVersion: "1.0",
		Capabilities: []string{"shell", "shell-lint"}, LicenseSlots: 1, Scope: fmt.Sprintf("project:%d", projectB.ID),
	})
	if got, err := fx.service.PickJob(ctx, scopedRunner.ID, "runner-token", apiMeta()); err != nil || got.Job != nil {
		t.Fatalf("scoped runner must not pick other project job: %+v err=%v", got, err)
	}
	containerRunner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-container", OS: "linux", EngineVersion: "1.0",
		Capabilities: []string{"container", "container-build"}, LicenseSlots: 1, Scope: "global",
	})
	if got, err := fx.service.PickJob(ctx, containerRunner.ID, "runner-token", apiMeta()); err != nil || got.Job == nil || got.Job.ID != containerJob.ID || got.Job.Executor != "container" {
		t.Fatalf("container runner should pick first queued container job: %+v err=%v", got, err)
	}
	// Complete published container job via the same token with an artifact to exercise completion audit.
	artifactContent := []byte("container artifact\n")
	artifactDigest := uploadObject(t, fx, artifactContent)
	containerJobState, err := fx.service.GetJob(ctx, fx.user, containerJob.ID)
	if err != nil {
		t.Fatalf("GetJob container: %v", err)
	}
	if containerJobState.Status != model.JobRunning || containerJobState.RunnerID == nil || *containerJobState.RunnerID != containerRunner.ID {
		t.Fatalf("container job state after pick = %+v", containerJobState)
	}
	// Quota integration at completion: narrow quota below artifact addition, reject, then allow retry.
	usage, err := fx.service.GetProjectStorageQuota(ctx, fx.user, "project-a")
	if err != nil {
		t.Fatalf("GetProjectStorageQuota: %v", err)
	}
	if _, err := fx.service.UpdateProjectStorageQuota(ctx, fx.user, "project-a", int64Ptr(usage.UsedBytes), apiMeta()); err != nil {
		t.Fatalf("narrow quota: %v", err)
	}
	// Retrieve job token via a second pick impossible; use direct completion through picked token? We need token from pick result.
	// Pick result above returned token in got.Job; reuse by picking instead below for shell separately.
	// Complete container job with its picked token captured by re-picking is not possible, so complete a new shell job below.
	_ = artifactDigest

	// Capture a shell job pick/token and test completion quota + executor audit.
	shellRunner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-shell", OS: "linux", EngineVersion: "1.0",
		Capabilities: []string{"shell", "shell-lint"}, LicenseSlots: 1, Scope: "global",
	})
	pickedShell, err := fx.service.PickJob(ctx, shellRunner.ID, "runner-token", apiMeta())
	if err != nil || pickedShell.Job == nil || pickedShell.Job.ID != shellJob.ID || pickedShell.Job.Executor != "shell" ||
		pickedShell.Job.JobDefinition.Name != "shell-lint" {
		t.Fatalf("shell pick = %+v err=%v", pickedShell, err)
	}
	if _, err := fx.service.CompleteRunnerJob(ctx, shellJob.ID, pickedShell.Job.JobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0,
		Artifacts: []service.JobCompletionArtifact{{
			Name: "out/lint.txt", ContentType: "text/plain; charset=utf-8",
			SizeBytes: int64(len(artifactContent)), SHA256: artifactDigest,
		}},
	}, apiMeta()); model.Code(err) != "quota_exceeded" {
		t.Fatalf("quota-rejected shell completion code = %q", model.Code(err))
	}
	stillRunning, err := fx.service.GetJob(ctx, fx.user, shellJob.ID)
	if err != nil || stillRunning.Status != model.JobRunning {
		t.Fatalf("shell job after quota rejection = %+v err=%v", stillRunning, err)
	}
	if _, err := fx.service.UpdateProjectStorageQuota(ctx, fx.user, "project-a", nil, apiMeta()); err != nil {
		t.Fatalf("unlimited quota: %v", err)
	}
	completed, err := fx.service.CompleteRunnerJob(ctx, shellJob.ID, pickedShell.Job.JobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0,
		Artifacts: []service.JobCompletionArtifact{{
			Name: "out/lint.txt", ContentType: "text/plain; charset=utf-8",
			SizeBytes: int64(len(artifactContent)), SHA256: artifactDigest,
		}},
	}, apiMeta())
	if err != nil || completed.Status != model.JobPassed || len(completed.Artifacts) != 1 {
		t.Fatalf("shell completion retry = %+v err=%v", completed, err)
	}
	var completedAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'job.completed' AND id = (SELECT MAX(id) FROM audit_events WHERE action = 'job.completed')`).Scan(&completedAudit); err != nil {
		t.Fatalf("load job.completed audit: %v", err)
	}
	if !strings.Contains(completedAudit, `"executor":"shell"`) {
		t.Fatalf("job.completed audit missing executor: %s", completedAudit)
	}
	var quotaRejectedCount int
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'project.quota_rejected'`).Scan(&quotaRejectedCount)
	if quotaRejectedCount == 0 {
		t.Fatalf("expected quota rejection audit")
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
