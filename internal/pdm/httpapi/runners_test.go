package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
)

func TestRunnerCredentialsHTTPMigrationRotationRevocationAndStrictEnrollment(t *testing.T) {
	env := newTestEnv(t)
	repoID := createRepoForAPI(t, env)
	commit := seedCommitViaHTTP(t, env, repoID, "prm.project.json", []byte(`{"version":"1.0"}`))
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)

	// Legacy shared-token registration returns one-time per-runner credential.
	rec := env.request(t, http.MethodPost, "/api/v1/runner/register", env.runnerToken, map[string]any{
		"name": "runner-1", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"},
		"license_slots": 1, "scope": "global",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy register status=%d body=%s", rec.Code, rec.Body.String())
	}
	var runner model.Runner
	if err := json.Unmarshal(rec.Body.Bytes(), &runner); err != nil {
		t.Fatalf("decode runner: %v", err)
	}
	if !strings.HasPrefix(runner.RunnerToken, "pdp_runner_") || runner.Status != model.RunnerStatusOnline {
		t.Fatalf("unexpected legacy registration: %+v", runner)
	}
	credentialToken := runner.RunnerToken
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", credentialToken, map[string]any{"runner_id": runner.ID}); rec.Code != http.StatusOK {
		t.Fatalf("credential heartbeat status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", env.runnerToken, map[string]any{"runner_id": runner.ID}); rec.Code != http.StatusOK {
		t.Fatalf("legacy heartbeat status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Check a job queued for cancel/retry flow.
	rec = env.request(t, http.MethodPost, repoPath+"/jobs", env.token, map[string]any{
		"commit_sha": commit, "required_engine_version": "dev", "required_adapters": []string{"freecad"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create job status=%d body=%s", rec.Code, rec.Body.String())
	}
	var job model.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &job)
	jobPath := "/api/v1/jobs/" + strconv.FormatInt(job.ID, 10)
	rec = env.request(t, http.MethodPost, "/api/v1/runner/tasks/pick", credentialToken, map[string]any{"runner_id": runner.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("pick status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pick pickResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &pick); err != nil || pick.Job == nil || pick.Job.ID != job.ID || pick.Job.JobToken == "" {
		t.Fatalf("pick = %+v err=%v", pick, err)
	}
	jobToken := pick.Job.JobToken

	// Admin credential rotation: old token loses access, new token works.
	rec = env.request(t, http.MethodPost, "/api/v1/runners/"+strconv.FormatInt(runner.ID, 10)+"/credentials/rotate", env.token, map[string]any{"label": "rotated"})
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate status=%d body=%s", rec.Code, rec.Body.String())
	}
	var rotated model.RunnerCredentialIssue
	if err := json.Unmarshal(rec.Body.Bytes(), &rotated); err != nil || !strings.HasPrefix(rotated.Token, "pdp_runner_") ||
		rotated.Credential.Label != "rotated" || rotated.Credential.RunnerID != runner.ID {
		t.Fatalf("rotate = %+v err=%v", rotated, err)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", credentialToken, map[string]any{"runner_id": runner.ID}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old credential heartbeat status=%d, want 401", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", rotated.Token, map[string]any{"runner_id": runner.ID}); rec.Code != http.StatusOK {
		t.Fatalf("new credential heartbeat status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/runners/"+strconv.FormatInt(runner.ID, 10)+"/credentials", env.token, nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), rotated.Token) || strings.Contains(rec.Body.String(), "token_hash") {
		t.Fatalf("credentials list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var credentials runnerCredentialsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &credentials); err != nil || len(credentials.Credentials) != 2 {
		t.Fatalf("credentials = %+v err=%v", credentials, err)
	}
	// Runner list/get (admin) reconciles and redacts tokens.
	rec = env.request(t, http.MethodGet, "/api/v1/runners?limit=10&offset=0", env.token, nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), rotated.Token) {
		t.Fatalf("list runners status=%d body=%s", rec.Code, rec.Body.String())
	}
	var runners runnersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &runners); err != nil || runners.Total != 1 || len(runners.Runners) != 1 || runners.Runners[0].ID != runner.ID {
		t.Fatalf("runners = %+v err=%v", runners, err)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/runners/"+strconv.FormatInt(runner.ID, 10), env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("get runner status=%d", rec.Code)
	}

	// Authorized job cancel: invalidates job token; retry requeues with attempt count.
	rec = env.request(t, http.MethodPost, jobPath+"/cancel", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel job status=%d body=%s", rec.Code, rec.Body.String())
	}
	var canceled model.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &canceled)
	if canceled.Status != model.JobCanceled || canceled.FinishedAt == nil {
		t.Fatalf("canceled job = %+v", canceled)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/jobs/"+strconv.FormatInt(job.ID, 10)+"/complete", jobToken, map[string]any{"status": "passed", "exit_code": 0}); rec.Code != http.StatusUnauthorized || decodeErrorCode(t, rec) != "invalid_job_token" {
		t.Fatalf("completed canceled job status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, jobPath+"/cancel", env.token, nil); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "invalid_job_state" {
		t.Fatalf("double cancel status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, jobPath+"/retry", env.token, map[string]any{"reason": "operator retry"})
	if rec.Code != http.StatusOK {
		t.Fatalf("retry job status=%d body=%s", rec.Code, rec.Body.String())
	}
	var retried model.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &retried)
	if retried.Status != model.JobQueued || retried.AttemptCount != 1 || retried.RunnerID != nil {
		t.Fatalf("retried job = %+v", retried)
	}
	if rec = env.request(t, http.MethodPost, jobPath+"/requeue", env.token, nil); rec.Code != http.StatusConflict {
		t.Fatalf("requeue queued job status=%d, want 409", rec.Code)
	}

	// Revoke runner credentials then runner itself.
	rec = env.request(t, http.MethodDelete, "/api/v1/runners/"+strconv.FormatInt(runner.ID, 10)+"/credentials", env.token, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revoked_count":1`) {
		t.Fatalf("revoke credentials status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", rotated.Token, map[string]any{"runner_id": runner.ID}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked credential heartbeat status=%d, want 401", rec.Code)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runners/"+strconv.FormatInt(runner.ID, 10)+"/revoke", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke runner status=%d body=%s", rec.Code, rec.Body.String())
	}
	var revokedRunner model.Runner
	_ = json.Unmarshal(rec.Body.Bytes(), &revokedRunner)
	if revokedRunner.Status != model.RunnerStatusRevoked || revokedRunner.RevokedAt == nil {
		t.Fatalf("revoked runner = %+v", revokedRunner)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", env.runnerToken, map[string]any{"runner_id": runner.ID}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "runner_revoked" {
		t.Fatalf("revoked runner legacy heartbeat status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Strict-mode env: shared token rejected; admin enrollment + credential works.
	strictEnv := newTestEnv(t)
	if err := strictEnv.service.ConfigureRunnerLifecycle(false, time.Minute, 5*time.Minute, 30*time.Minute, "requeue"); err != nil {
		t.Fatalf("ConfigureRunnerLifecycle: %v", err)
	}
	strictEnv.handler = configuredHandler(strictEnv, func(cfg *Config) { cfg.DisableRunnerLegacyToken = true })
	rec = strictEnv.request(t, http.MethodPost, "/api/v1/runner/register", strictEnv.runnerToken, map[string]any{
		"name": "strict-1", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"}, "license_slots": 1, "scope": "global",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("strict legacy register status=%d, want 401", rec.Code)
	}
	rec = strictEnv.request(t, http.MethodPost, "/api/v1/runners", strictEnv.token, map[string]any{
		"name": "strict-1", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"},
		"capabilities": []string{"engine"}, "license_slots": 1, "scope": "global", "label": "created",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("enroll runner status=%d body=%s", rec.Code, rec.Body.String())
	}
	var enrollment model.RunnerEnrollment
	if err := json.Unmarshal(rec.Body.Bytes(), &enrollment); err != nil || !strings.HasPrefix(enrollment.Token, "pdp_runner_") ||
		enrollment.Runner.Status != model.RunnerStatusOffline {
		t.Fatalf("enrollment = %+v err=%v", enrollment, err)
	}
	if rec = strictEnv.request(t, http.MethodPost, "/api/v1/runners", strictEnv.token, map[string]any{
		"name": "strict-1", "os": "linux", "engine_version": "dev", "license_slots": 1, "scope": "global",
	}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "runner_exists" {
		t.Fatalf("duplicate enroll status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = strictEnv.request(t, http.MethodPost, "/api/v1/runner/register", enrollment.Token, map[string]any{
		"name": "strict-1", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"},
		"capabilities": []string{"engine"}, "license_slots": 1, "scope": "global",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("strict credential register status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = strictEnv.request(t, http.MethodPost, "/api/v1/runner/heartbeat", enrollment.Token, map[string]any{"runner_id": enrollment.Runner.ID}); rec.Code != http.StatusOK {
		t.Fatalf("strict credential heartbeat status=%d body=%s", rec.Code, rec.Body.String())
	}
}
