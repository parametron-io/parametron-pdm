package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func seedRepoFiles(t *testing.T, fx fixture, repoID int64, key string, files map[string][]byte) string {
	t.Helper()
	ctx := context.Background()
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	changes := make([]model.CheckinChange, 0, len(paths))
	for _, path := range paths {
		digest := uploadObject(t, fx, files[path])
		changes = append(changes, model.CheckinChange{Path: path, Action: "add", SHA256: digest})
	}
	checkout := mustCheckout(t, fx, fx.user, repoID, paths...)
	result, err := fx.service.Checkin(ctx, fx.user, repoID, service.CheckinInput{
		IdempotencyKey: key,
		Changes:        changes,
	}, apiMeta())
	if err != nil {
		t.Fatalf("seed checkin: %v", err)
	}
	mustRelease(t, fx, fx.user, repoID, checkout.LockGroupID)
	return result.CommitSHA
}

func registerTestRunner(t *testing.T, fx fixture, token string, input service.RunnerRegistrationInput) model.Runner {
	t.Helper()
	runner, err := fx.service.RegisterRunner(context.Background(), token, input)
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	return runner
}

func createTestJob(t *testing.T, fx fixture, repoID int64, input service.CreateJobInput) model.Job {
	t.Helper()
	job, err := fx.service.CreateJob(context.Background(), fx.user, repoID, input, apiMeta())
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	return job
}

func TestRunnerRegistrationScopeAndHeartbeat(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)

	global := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-1", OS: "linux", EngineVersion: "1.0", Adapters: []string{"freecad"}, LicenseSlots: 2, Scope: "global",
	})
	if global.ID == 0 || global.ProjectID != nil || global.Status != "online" || global.LicenseSlots != 2 ||
		len(global.Adapters) != 1 || global.LastHeartbeatAt == "" {
		t.Fatalf("unexpected global runner: %+v", global)
	}

	scoped := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-scoped", OS: "linux", EngineVersion: "1.0", Adapters: []string{"freecad"}, LicenseSlots: 1,
		Scope: fmt.Sprintf("project:%d", repo.ProjectID),
	})
	if scoped.ProjectID == nil || *scoped.ProjectID != repo.ProjectID {
		t.Fatalf("unexpected scoped runner: %+v", scoped)
	}

	if _, err := fx.service.RegisterRunner(ctx, "runner-token", service.RunnerRegistrationInput{
		Name: "bad-scope", OS: "linux", EngineVersion: "1.0", LicenseSlots: 1, Scope: "org:x",
	}); model.Code(err) != "invalid_scope" {
		t.Fatalf("bad scope code = %q, want invalid_scope", model.Code(err))
	}
	if _, err := fx.service.RegisterRunner(ctx, "runner-token", service.RunnerRegistrationInput{
		Name: "missing-scope", OS: "linux", EngineVersion: "1.0", LicenseSlots: 1, Scope: "project:9999",
	}); model.Code(err) != "not_found" {
		t.Fatalf("missing project scope code = %q, want not_found", model.Code(err))
	}

	beat, err := fx.service.HeartbeatRunner(ctx, global.ID, "runner-token")
	if err != nil || beat.ID != global.ID || beat.Status != "online" {
		t.Fatalf("HeartbeatRunner = %+v, %v", beat, err)
	}
	if _, err := fx.service.HeartbeatRunner(ctx, global.ID, "wrong-token"); model.Code(err) != "forbidden" {
		t.Fatalf("wrong token heartbeat code = %q, want forbidden", model.Code(err))
	}
}

func TestCreateJobDefaultsAndValidation(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	commit := seedRepoFiles(t, fx, repo.ID, "seed-commit", map[string][]byte{
		"prm.project.json": []byte(`{"version":"1.0"}`),
	})

	job := createTestJob(t, fx, repo.ID, service.CreateJobInput{
		RequiredAdapters: []string{" freecad ", "freecad"},
	})
	if job.Status != model.JobQueued || job.WorkflowName != "engine" || job.TriggerEvent != "manual" ||
		job.CommitSHA != commit || len(job.RequiredAdapters) != 1 || job.RequiredAdapters[0] != "freecad" {
		t.Fatalf("unexpected default job: %+v", job)
	}

	if _, err := fx.service.CreateJob(ctx, fx.user, repo.ID, service.CreateJobInput{WorkflowName: "shell"}, apiMeta()); model.Code(err) != "unsupported_workflow" {
		t.Fatalf("workflow code = %q, want unsupported_workflow", model.Code(err))
	}
	if _, err := fx.service.CreateJob(ctx, fx.user, repo.ID, service.CreateJobInput{CommitSHA: "xyz"}, apiMeta()); model.Code(err) != "invalid_commit" {
		t.Fatalf("invalid commit code = %q, want invalid_commit", model.Code(err))
	}
	if _, err := fx.service.CreateJob(ctx, fx.user, repo.ID, service.CreateJobInput{CommitSHA: strings.Repeat("a", 40)}, apiMeta()); model.Code(err) != "invalid_commit" {
		t.Fatalf("missing commit code = %q, want invalid_commit", model.Code(err))
	}
	if _, err := fx.service.CreateJob(ctx, fx.user, 9999, service.CreateJobInput{}, apiMeta()); model.Code(err) != "not_found" {
		t.Fatalf("missing repo code = %q, want not_found", model.Code(err))
	}

	emptyRepo, err := fx.service.CreateRepository(ctx, fx.user, "project-a", service.CreateRepositoryInput{Slug: "empty-repo"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository empty: %v", err)
	}
	if _, err := fx.service.CreateJob(ctx, fx.user, emptyRepo.ID, service.CreateJobInput{}, apiMeta()); model.Code(err) != "invalid_commit" {
		t.Fatalf("empty repo code = %q, want invalid_commit", model.Code(err))
	}
}

func TestPickJobEligibilityLicenseSlotsAndWorkspace(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	commit := seedRepoFiles(t, fx, repo.ID, "seed-commit", map[string][]byte{
		"prm.project.json": []byte(`{"version":"1.0"}`),
		"src/input.txt":    []byte("input content\n"),
	})
	jobRequirement := createTestJob(t, fx, repo.ID, service.CreateJobInput{
		CommitSHA: commit, RequiredEngineVersion: "2.0", RequiredAdapters: []string{"solidworks"},
	})

	projectB, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "project-b", Name: "Project B"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject B: %v", err)
	}
	scoped := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-scope", OS: "linux", EngineVersion: "2.0", Adapters: []string{"solidworks", "freecad"},
		LicenseSlots: 1, Scope: fmt.Sprintf("project:%d", projectB.ID),
	})
	picked, err := fx.service.PickJob(ctx, scoped.ID, "runner-token", apiMeta())
	if err != nil || picked.Job != nil {
		t.Fatalf("scope mismatch pick = %+v, %v", picked, err)
	}

	registered := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-global", OS: "linux", EngineVersion: "1.0", Adapters: []string{"freecad"},
		LicenseSlots: 1, Scope: "global",
	})
	if picked, err := fx.service.PickJob(ctx, registered.ID, "runner-token", apiMeta()); err != nil || picked.Job != nil {
		t.Fatalf("version/adapter mismatch pick = %+v, %v", picked, err)
	}

	registered = registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-global", OS: "linux", EngineVersion: "2.0", Adapters: []string{"solidworks", "freecad"},
		LicenseSlots: 1, Scope: "global",
	})
	picked, err = fx.service.PickJob(ctx, registered.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil {
		t.Fatalf("eligible pick = %+v, %v", picked, err)
	}
	jobA := picked.Job
	if jobA.ID != jobRequirement.ID || jobA.Executor != "engine" || jobA.JobToken == "" || jobA.TokenExpiresAt == "" ||
		jobA.Workspace.BaseCommitSHA != commit || len(jobA.Workspace.Files) != 2 {
		t.Fatalf("unexpected picked job: %+v", jobA)
	}
	for _, file := range jobA.Workspace.Files {
		if file.DownloadURL == "" || !strings.HasPrefix(file.DownloadURL, "/api/v1/objects/"+file.SHA256+"?") {
			t.Fatalf("unexpected workspace file: %+v", file)
		}
	}
	runningJob, err := fx.service.GetJob(ctx, fx.user, jobA.ID)
	if err != nil || runningJob.Status != model.JobRunning || runningJob.RunnerID == nil || *runningJob.RunnerID != registered.ID {
		t.Fatalf("running job = %+v, %v", runningJob, err)
	}

	jobB := createTestJob(t, fx, repo.ID, service.CreateJobInput{CommitSHA: commit})
	jobC := createTestJob(t, fx, repo.ID, service.CreateJobInput{CommitSHA: commit})
	if picked, err := fx.service.PickJob(ctx, registered.ID, "runner-token", apiMeta()); err != nil || picked.Job != nil {
		t.Fatalf("license-slot full pick = %+v, %v", picked, err)
	}

	completed, err := fx.service.CompleteRunnerJob(ctx, jobA.ID, jobA.JobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, NormalizedRecord: json.RawMessage(`{"schemaVersion":"1.0"}`),
	}, apiMeta())
	if err != nil || completed.Status != model.JobPassed {
		t.Fatalf("complete jobA = %+v, %v", completed, err)
	}
	if _, err := fx.service.CompleteRunnerJob(ctx, jobA.ID, jobA.JobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0,
	}, apiMeta()); model.Code(err) != "invalid_job_token" {
		t.Fatalf("reused job token code = %q, want invalid_job_token", model.Code(err))
	}

	picked, err = fx.service.PickJob(ctx, registered.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != jobB.ID {
		t.Fatalf("pick after completion = %+v, %v (want job %d)", picked, err, jobB.ID)
	}
	if picked.Job.ID != jobB.ID || jobC.ID == jobB.ID {
		t.Fatalf("unexpected pick order: %+v", picked.Job)
	}
}

func TestCompleteRunnerJobArtifactValidation(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	commit := seedRepoFiles(t, fx, repo.ID, "seed-commit", map[string][]byte{
		"prm.project.json": []byte(`{"version":"1.0"}`),
	})
	runner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-1", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"}, LicenseSlots: 2, Scope: "global",
	})
	job := createTestJob(t, fx, repo.ID, service.CreateJobInput{CommitSHA: commit})
	picked, err := fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil {
		t.Fatalf("pick: %+v, %v", picked, err)
	}
	jobToken := picked.Job.JobToken

	content := []byte("artifact bytes\n")
	digest := digestBytes(content)

	if _, err := fx.service.CreateRunnerArtifactUploadTarget(ctx, job.ID, "wrong-token", digest, int64(len(content))); model.Code(err) != "invalid_job_token" {
		t.Fatalf("wrong token code = %q, want invalid_job_token", model.Code(err))
	}
	if _, err := fx.service.CreateRunnerArtifactUploadTarget(ctx, job.ID+1, jobToken, digest, int64(len(content))); model.Code(err) != "invalid_job_token" {
		t.Fatalf("wrong job token code = %q, want invalid_job_token", model.Code(err))
	}
	if _, err := fx.service.CreateRunnerArtifactUploadTarget(ctx, job.ID, jobToken, "bad", int64(len(content))); model.Code(err) != "invalid_sha256" {
		t.Fatalf("bad sha code = %q, want invalid_sha256", model.Code(err))
	}
	if _, err := fx.service.CreateRunnerArtifactUploadTarget(ctx, job.ID, jobToken, digest, -1); model.Code(err) != "invalid_request" {
		t.Fatalf("negative size code = %q, want invalid_request", model.Code(err))
	}
	target, err := fx.service.CreateRunnerArtifactUploadTarget(ctx, job.ID, jobToken, digest, int64(len(content)))
	if err != nil || target.AlreadyPresent || !strings.HasPrefix(target.UploadURL, "/api/v1/objects/"+digest+"?") {
		t.Fatalf("upload target = %+v, %v", target, err)
	}
	if _, err := fx.objects.Put(ctx, digest, bytes.NewReader(content)); err != nil {
		t.Fatalf("upload artifact object: %v", err)
	}
	targetAgain, err := fx.service.CreateRunnerArtifactUploadTarget(ctx, job.ID, jobToken, digest, int64(len(content)))
	if err != nil || !targetAgain.AlreadyPresent {
		t.Fatalf("second upload target = %+v, %v", targetAgain, err)
	}
	if _, err := fx.service.CreateRunnerArtifactUploadTarget(ctx, job.ID, jobToken, digest, int64(len(content))+1); model.Code(err) != "object_conflict" {
		t.Fatalf("size conflict code = %q, want object_conflict", model.Code(err))
	}

	missingDigest := strings.Repeat("f", 64)
	invalidCases := []struct {
		name  string
		input service.JobCompletionInput
		code  string
	}{
		{"invalid status", service.JobCompletionInput{Status: "queued", ExitCode: 0}, "invalid_job_status"},
		{"passed nonzero", service.JobCompletionInput{Status: "passed", ExitCode: 1}, "invalid_request"},
		{"passed with failure", service.JobCompletionInput{Status: "passed", ExitCode: 0, Failure: &model.JobFailure{Code: "x", Message: "y"}}, "invalid_request"},
		{"invalid record", service.JobCompletionInput{Status: "passed", ExitCode: 0, NormalizedRecord: json.RawMessage(`{`)}, "invalid_request"},
		{"missing object", service.JobCompletionInput{Status: "passed", ExitCode: 0, Artifacts: []service.JobCompletionArtifact{{Name: "a", ContentType: "text/plain", SizeBytes: 1, SHA256: missingDigest}}}, "missing_object"},
		{"size conflict", service.JobCompletionInput{Status: "passed", ExitCode: 0, Artifacts: []service.JobCompletionArtifact{{Name: "a", ContentType: "text/plain", SizeBytes: 1, SHA256: digest}}}, "object_conflict"},
		{"duplicate names", service.JobCompletionInput{Status: "passed", ExitCode: 0, Artifacts: []service.JobCompletionArtifact{
			{Name: "a", ContentType: "text/plain", SizeBytes: int64(len(content)), SHA256: digest},
			{Name: "a", ContentType: "text/plain", SizeBytes: int64(len(content)), SHA256: digest},
		}}, "invalid_artifact"},
		{"missing content type", service.JobCompletionInput{Status: "passed", ExitCode: 0, Artifacts: []service.JobCompletionArtifact{{Name: "a", SizeBytes: int64(len(content)), SHA256: digest}}}, "invalid_artifact"},
	}
	for _, tc := range invalidCases {
		if _, err := fx.service.CompleteRunnerJob(ctx, job.ID, jobToken, tc.input, apiMeta()); model.Code(err) != tc.code {
			t.Fatalf("%s: code = %q, want %q (err=%v)", tc.name, model.Code(err), tc.code, err)
		}
	}

	completed, err := fx.service.CompleteRunnerJob(ctx, job.ID, jobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0,
		NormalizedRecord: json.RawMessage(`{"schemaVersion":"1.0","packageKey":"test"}`),
		Artifacts: []service.JobCompletionArtifact{{
			Name: "products/Box/Box.step", ContentType: "model/step", SizeBytes: int64(len(content)), SHA256: digest,
		}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CompleteRunnerJob: %v", err)
	}
	if completed.Status != model.JobPassed || len(completed.Artifacts) != 1 {
		t.Fatalf("completed job = %+v", completed)
	}
	artifact := completed.Artifacts[0]
	if artifact.Name != "products/Box/Box.step" || artifact.ContentType != "model/step" ||
		artifact.SizeBytes != int64(len(content)) || artifact.SHA256 != digest ||
		artifact.StorageKey != digest[:2]+"/"+digest || artifact.JobID != job.ID || artifact.CommitSHA != commit {
		t.Fatalf("artifact = %+v", artifact)
	}
	if string(completed.NormalizedRecord) != `{"schemaVersion":"1.0","packageKey":"test"}` {
		t.Fatalf("normalized record = %s", completed.NormalizedRecord)
	}

	// Failed completion stores explicit failure details.
	failedJob := createTestJob(t, fx, repo.ID, service.CreateJobInput{CommitSHA: commit})
	picked, err = fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != failedJob.ID {
		t.Fatalf("second pick = %+v, %v", picked, err)
	}
	failed, err := fx.service.CompleteRunnerJob(ctx, failedJob.ID, picked.Job.JobToken, service.JobCompletionInput{
		Status: "failed", ExitCode: 7,
		Failure: &model.JobFailure{Code: "engine_exit_nonzero", Message: "engine exited with code 7", LogTail: "boom"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CompleteRunnerJob failed: %v", err)
	}
	if failed.Status != model.JobFailed || failed.ExitCode == nil || *failed.ExitCode != 7 ||
		failed.Failure == nil || failed.Failure.Code != "engine_exit_nonzero" || failed.Failure.LogTail != "boom" {
		t.Fatalf("failed job = %+v", failed)
	}
	if len(failed.Artifacts) != 0 {
		t.Fatalf("failed job artifacts = %+v", failed.Artifacts)
	}

	var completedAudits int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.completed'`).Scan(&completedAudits); err != nil || completedAudits != 2 {
		t.Fatalf("job.completed audit count = %d, %v", completedAudits, err)
	}
}

func TestConcurrentPickAssignsJobOnce(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	commit := seedRepoFiles(t, fx, repo.ID, "seed-commit", map[string][]byte{
		"prm.project.json": []byte(`{"version":"1.0"}`),
	})
	job := createTestJob(t, fx, repo.ID, service.CreateJobInput{CommitSHA: commit})
	runnerA := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-a", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"}, LicenseSlots: 1, Scope: "global",
	})
	runnerB := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-b", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"}, LicenseSlots: 1, Scope: "global",
	})

	type outcome struct {
		result service.PickResult
		err    error
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup
	for _, runnerID := range []int64{runnerA.ID, runnerB.ID} {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			result, err := fx.service.PickJob(ctx, id, "runner-token", apiMeta())
			results <- outcome{result: result, err: err}
		}(runnerID)
	}
	wg.Wait()
	close(results)
	pickedCount := 0
	for o := range results {
		if o.err != nil {
			t.Fatalf("concurrent pick error: %v", o.err)
		}
		if o.result.Job != nil {
			pickedCount++
			if o.result.Job.ID != job.ID {
				t.Fatalf("picked unexpected job %d", o.result.Job.ID)
			}
		}
	}
	if pickedCount != 1 {
		t.Fatalf("picked count = %d, want 1", pickedCount)
	}
	assigned, err := fx.service.GetJob(ctx, fx.user, job.ID)
	if err != nil || assigned.Status != model.JobRunning || assigned.RunnerID == nil {
		t.Fatalf("assigned job = %+v, %v", assigned, err)
	}
	// Clean up with a direct store completion to release the token/lock state.
	exitCode := 0
	if err := fx.store.CompleteJob(ctx, store.CompleteJobParams{
		JobID: assigned.ID, RunnerID: *assigned.RunnerID, Status: model.JobPassed, ExitCode: &exitCode,
		Origin: audit.OriginRunner, Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("cleanup complete: %v", err)
	}
}
