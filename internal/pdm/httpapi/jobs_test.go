package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
)

type pickedJobHTTP struct {
	ID        int64  `json:"id"`
	RepoID    int64  `json:"repo_id"`
	CommitSHA string `json:"commit_sha"`
	Executor  string `json:"executor"`
	JobToken  string `json:"job_token"`
	Workspace struct {
		BaseCommitSHA string `json:"base_commit_sha"`
		Files         []struct {
			Path        string `json:"path"`
			SHA256      string `json:"sha256"`
			SizeBytes   int64  `json:"size_bytes"`
			DownloadURL string `json:"download_url"`
		} `json:"files"`
	} `json:"workspace"`
	TokenExpiresAt string `json:"token_expires_at"`
}

type pickResponseHTTP struct {
	Job *pickedJobHTTP `json:"job"`
}

func seedCommitViaHTTP(t *testing.T, env testEnv, repoID int64, path string, content []byte) string {
	t.Helper()
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	digest := shaHexHTTP(content)

	rec := env.request(t, http.MethodPost, repoPath+"/objects", env.token, map[string]any{
		"sha256": digest, "size_bytes": len(content),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("seed upload target status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var target uploadTargetHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &target); err != nil {
		t.Fatalf("decode upload target: %v", err)
	}
	uploadURL, err := url.Parse(target.UploadURL)
	if err != nil {
		t.Fatalf("parse upload url: %v", err)
	}
	if uploadRec := rawRequest(env, http.MethodPut, uploadURL.RequestURI(), content); uploadRec.Code != http.StatusOK {
		t.Fatalf("seed upload status = %d (body=%s)", uploadRec.Code, uploadRec.Body.String())
	}

	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{"paths": []string{path}})
	if rec.Code != http.StatusOK {
		t.Fatalf("seed checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkout checkoutResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode seed checkout: %v", err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", env.token, map[string]any{
		"base_commit_sha": "", "idempotency_key": "seed-commit",
		"changes": []map[string]any{{"path": path, "action": "add", "sha256": digest}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("seed checkin status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkin checkinResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkin); err != nil {
		t.Fatalf("decode seed checkin: %v", err)
	}
	rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+checkout.LockGroupID, env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("seed lock release status = %d", rec.Code)
	}
	return checkin.CommitSHA
}

func TestRunnerProtocolHTTPFlow(t *testing.T) {
	env := newTestEnv(t)
	repoID := createRepoForAPI(t, env)
	commit := seedCommitViaHTTP(t, env, repoID, "prm.project.json", []byte(`{"version":"1.0"}`))
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)

	// Job trigger requires the bootstrap bearer token.
	rec := env.request(t, http.MethodPost, repoPath+"/jobs", "", map[string]any{})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("create job without auth status = %d, want 401", rec.Code)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/jobs", env.token, map[string]any{
		"commit_sha": commit, "required_engine_version": "dev", "required_adapters": []string{"freecad"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create job status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var job model.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	if job.ID == 0 || job.Status != model.JobQueued || job.WorkflowName != "engine" ||
		job.TriggerEvent != "manual" || job.CommitSHA != commit {
		t.Fatalf("unexpected job: %+v", job)
	}
	jobPath := "/api/v1/jobs/" + strconv.FormatInt(job.ID, 10)
	rec = env.request(t, http.MethodGet, jobPath, env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get job status = %d", rec.Code)
	}

	// Runner protocol endpoints reject the bootstrap token and require the runner token.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", env.token, map[string]any{
		"name": "runner-1", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"},
		"license_slots": 1, "scope": "global",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("register with bootstrap token status = %d, want 401", rec.Code)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", env.runnerToken, map[string]any{
		"name": "runner-1", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"},
		"license_slots": 1, "scope": "global",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("register status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var runner model.Runner
	if err := json.Unmarshal(rec.Body.Bytes(), &runner); err != nil {
		t.Fatalf("decode runner: %v", err)
	}
	if runner.ID == 0 || runner.Name != "runner-1" || runner.LicenseSlots != 1 || runner.Status != "online" {
		t.Fatalf("unexpected runner: %+v", runner)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", env.runnerToken, map[string]any{"runner_id": runner.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat status = %d (body=%s)", rec.Code, rec.Body.String())
	}

	// Pick the queued job.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/tasks/pick", env.runnerToken, map[string]any{"runner_id": runner.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("pick status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var pick pickResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &pick); err != nil {
		t.Fatalf("decode pick: %v", err)
	}
	if pick.Job == nil || pick.Job.ID != job.ID || pick.Job.JobToken == "" || pick.Job.Executor != "engine" ||
		len(pick.Job.Workspace.Files) != 1 || pick.Job.Workspace.Files[0].Path != "prm.project.json" {
		t.Fatalf("unexpected pick: %+v", pick.Job)
	}
	picked := pick.Job
	workspaceFile := picked.Workspace.Files[0]
	downloadURL, err := url.Parse(workspaceFile.DownloadURL)
	if err != nil {
		t.Fatalf("parse workspace download url: %v", err)
	}
	downloadRec := rawRequest(env, http.MethodGet, downloadURL.RequestURI(), nil)
	if downloadRec.Code != http.StatusOK || string(downloadRec.Body.Bytes()) != `{"version":"1.0"}` {
		t.Fatalf("workspace download status=%d body=%q", downloadRec.Code, downloadRec.Body.String())
	}

	// License slot is occupied while the job runs; a second pick gets no job.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/tasks/pick", env.runnerToken, map[string]any{"runner_id": runner.ID})
	var secondPick pickResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &secondPick); err != nil || secondPick.Job != nil {
		t.Fatalf("second pick = %+v, %v (want null job)", secondPick.Job, err)
	}

	// Runner artifact upload target with job-scoped token + presigned PUT.
	artifactContent := []byte("step-data\n")
	artifactDigest := shaHexHTTP(artifactContent)
	jobBase := "/api/v1/runner/jobs/" + strconv.FormatInt(job.ID, 10)
	rec = env.request(t, http.MethodPost, jobBase+"/objects", "", map[string]any{"sha256": artifactDigest, "size_bytes": len(artifactContent)})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("artifact target without token status = %d, want 401", rec.Code)
	}
	rec = env.request(t, http.MethodPost, jobBase+"/objects", picked.JobToken, map[string]any{
		"sha256": artifactDigest, "size_bytes": len(artifactContent),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("artifact target status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var artifactTarget uploadTargetHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &artifactTarget); err != nil {
		t.Fatalf("decode artifact target: %v", err)
	}
	artifactURL, err := url.Parse(artifactTarget.UploadURL)
	if err != nil {
		t.Fatalf("parse artifact url: %v", err)
	}
	if uploadRec := rawRequest(env, http.MethodPut, artifactURL.RequestURI(), artifactContent); uploadRec.Code != http.StatusOK {
		t.Fatalf("artifact upload status = %d", uploadRec.Code)
	}

	// Complete with job-scoped token.
	rec = env.request(t, http.MethodPost, jobBase+"/complete", picked.JobToken, map[string]any{
		"status": "passed", "exit_code": 0,
		"normalized_record": map[string]any{"schemaVersion": "1.0", "packageKey": "test"},
		"artifacts": []map[string]any{{
			"name": "products/Box/Box.step", "content_type": "model/step",
			"size_bytes": len(artifactContent), "sha256": artifactDigest,
		}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("complete status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var completed model.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &completed); err != nil {
		t.Fatalf("decode completed job: %v", err)
	}
	if completed.Status != model.JobPassed || len(completed.Artifacts) != 1 ||
		!strings.Contains(string(completed.NormalizedRecord), `"packageKey":"test"`) {
		t.Fatalf("unexpected completed job: %+v", completed)
	}

	// GET job shows final state and artifacts.
	rec = env.request(t, http.MethodGet, jobPath, env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get completed job status = %d", rec.Code)
	}
	var finalJob model.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &finalJob); err != nil {
		t.Fatalf("decode final job: %v", err)
	}
	if finalJob.Status != model.JobPassed || len(finalJob.Artifacts) != 1 ||
		finalJob.Artifacts[0].Name != "products/Box/Box.step" || finalJob.Artifacts[0].SHA256 != artifactDigest {
		t.Fatalf("unexpected final job: %+v", finalJob)
	}

	// Replaying complete with the consumed job token fails.
	rec = env.request(t, http.MethodPost, jobBase+"/complete", picked.JobToken, map[string]any{"status": "passed", "exit_code": 0})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed complete status = %d, want 401", rec.Code)
	}
	if code := decodeErrorCode(t, rec); code != "invalid_job_token" {
		t.Fatalf("replayed complete code = %q, want invalid_job_token", code)
	}

	// Pick sees no remaining jobs.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/tasks/pick", env.runnerToken, map[string]any{"runner_id": runner.ID})
	var emptyPick pickResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyPick); err != nil || emptyPick.Job != nil {
		t.Fatalf("empty pick = %+v, %v", emptyPick.Job, err)
	}

	var queuedAudits, pickedAudits, completedAudits int
	if err := env.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_events WHERE action = 'job.queued'`).Scan(&queuedAudits); err != nil ||
		queuedAudits != 1 {
		t.Fatalf("job.queued audits = %d, %v", queuedAudits, err)
	}
	if err := env.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_events WHERE action = 'job.picked'`).Scan(&pickedAudits); err != nil ||
		pickedAudits != 1 {
		t.Fatalf("job.picked audits = %d, %v", pickedAudits, err)
	}
	if err := env.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM audit_events WHERE action = 'job.completed'`).Scan(&completedAudits); err != nil ||
		completedAudits != 1 {
		t.Fatalf("job.completed audits = %d, %v", completedAudits, err)
	}
}

func TestJobsHTTPValidationErrors(t *testing.T) {
	env := newTestEnv(t)
	repoID := createRepoForAPI(t, env)
	seedCommitViaHTTP(t, env, repoID, "prm.project.json", []byte(`{"version":"1.0"}`))
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)

	rec := env.request(t, http.MethodPost, repoPath+"/jobs", env.token, map[string]any{"workflow_name": "shell"})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "unsupported_workflow" {
		t.Fatalf("unsupported workflow status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/jobs", env.token, map[string]any{"commit_sha": "bad"})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_commit" {
		t.Fatalf("invalid commit status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/repos/9999/jobs", env.token, map[string]any{})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing repo status = %d, want 404", rec.Code)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", env.runnerToken, map[string]any{
		"name": "runner-1", "os": "linux", "engine_version": "dev", "license_slots": 0, "scope": "global",
	})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("invalid registration status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runner/jobs/1/complete", "not-a-job-token", map[string]any{"status": "passed", "exit_code": 0})
	if rec.Code != http.StatusUnauthorized || decodeErrorCode(t, rec) != "invalid_job_token" {
		t.Fatalf("invalid job token status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/jobs/9999", env.token, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing job status = %d, want 404", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, repoPath+"/jobs", bytes.NewReader([]byte(`{"unknown":true}`)))
	req.Header.Set("Authorization", "Bearer "+env.token)
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("unknown job field status = %d, want 400", recorder.Code)
	}
}
