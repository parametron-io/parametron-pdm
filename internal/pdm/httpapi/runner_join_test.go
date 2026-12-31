package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/objstore/s3test"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

var joinKeyPattern = regexp.MustCompile(`^join-[abcdefghjkmnpqrstuvwxyz23456789]{5}-[abcdefghjkmnpqrstuvwxyz23456789]{5}-[abcdefghjkmnpqrstuvwxyz23456789]{5}-[abcdefghjkmnpqrstuvwxyz23456789]{5}$`)

func randomRunnerToken(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return "pdp_runner_" + hex.EncodeToString(buf)
}

func newStrictRunnerJoinEnv(t *testing.T) testEnv {
	t.Helper()
	env := newTestEnv(t)
	if err := env.service.ConfigureRunnerLifecycle(false, 90*time.Second, 5*time.Minute, 30*time.Minute, "requeue"); err != nil {
		t.Fatalf("ConfigureRunnerLifecycle: %v", err)
	}
	env.handler = NewHandler(Config{
		DB:                       env.db,
		Service:                  env.service,
		BootstrapToken:           env.token,
		RunnerToken:              env.runnerToken,
		BootstrapUser:            env.user,
		DisableRunnerLegacyToken: true,
	})
	return env
}

func createNonAdminToken(t *testing.T, env testEnv) string {
	t.Helper()
	ctx := context.Background()
	user, err := env.service.CreateUser(ctx, env.user, service.CreateUserInput{
		Username: "member", Email: "member@example.com", Password: "correct horse battery staple",
	}, service.RequestMeta{Origin: audit.OriginAPI})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	issued, err := env.service.IssueAPIToken(ctx, user, service.CreateAPITokenInput{Name: "member-tok"}, service.RequestMeta{Origin: audit.OriginAPI})
	if err != nil {
		t.Fatalf("IssueAPIToken: %v", err)
	}
	return issued.Token
}

func TestRunnerJoinKeyLifecycleErrorsConcurrencyAndIdempotency(t *testing.T) {
	env := newStrictRunnerJoinEnv(t)
	ctx := context.Background()
	nonAdminToken := createNonAdminToken(t, env)

	// Setup project, repo, and seed commit for job tests.
	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "cad", "name": "CAD"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	var proj model.Project
	_ = json.Unmarshal(rec.Body.Bytes(), &proj)
	rec = env.request(t, http.MethodPost, "/api/v1/projects/cad/repos", env.token, map[string]any{"slug": "parts"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	var repo model.Repository
	_ = json.Unmarshal(rec.Body.Bytes(), &repo)
	commitSHA := seedCommitViaHTTP(t, env, repo.ID, "README.md", []byte("seed"))

	// Non-admin cannot create join keys or request checks.
	if rec = env.request(t, http.MethodPost, "/api/v1/runners/join-keys", nonAdminToken, map[string]any{"name": "r1", "project_id": nil}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin join-keys status=%d, want 403", rec.Code)
	}
	// Invalid name -> 400 with field error.
	if rec = env.request(t, http.MethodPost, "/api/v1/runners/join-keys", env.token, map[string]any{"name": "bad name!", "project_id": nil}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_runner_name" {
		t.Fatalf("bad name status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Unknown project -> 404.
	if rec = env.request(t, http.MethodPost, "/api/v1/runners/join-keys", env.token, map[string]any{"name": "office-runner", "project_id": 9999}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Create join key for project-scoped runner.
	rec = env.request(t, http.MethodPost, "/api/v1/runners/join-keys", env.token, map[string]any{"name": "office-runner", "project_id": proj.ID})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create join key status=%d body=%s", rec.Code, rec.Body.String())
	}
	var issued service.RunnerJoinKeyIssue
	if err := json.Unmarshal(rec.Body.Bytes(), &issued); err != nil {
		t.Fatalf("decode join key issue: %v", err)
	}
	if !joinKeyPattern.MatchString(issued.JoinKey) {
		t.Fatalf("unexpected join key format: %q", issued.JoinKey)
	}
	if issued.Runner.Phase != model.RunnerPhaseWaiting || issued.Runner.JoinedAt != nil || issued.Runner.JoinExpiresAt == nil {
		t.Fatalf("unexpected waiting runner: %+v", issued.Runner)
	}
	if issued.Runner.Project == nil || issued.Runner.Project.ID != proj.ID || issued.Runner.Project.Slug != "cad" {
		t.Fatalf("unexpected runner project: %+v", issued.Runner.Project)
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, issued.ExpiresAt)
	if err != nil || time.Until(expiresAt) < 55*time.Minute || time.Until(expiresAt) > 65*time.Minute {
		t.Fatalf("unexpected expires_at: %q err=%v", issued.ExpiresAt, err)
	}

	// Taken name -> 409 runner_exists.
	if rec = env.request(t, http.MethodPost, "/api/v1/runners/join-keys", env.token, map[string]any{"name": "office-runner", "project_id": nil}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "runner_exists" {
		t.Fatalf("duplicate name status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Raw join key must not appear in DB runner columns.
	var storedHash string
	if err := env.db.QueryRowContext(ctx, `SELECT join_key_hash FROM runners WHERE id = ?`, issued.Runner.ID).Scan(&storedHash); err != nil || storedHash == "" || storedHash == issued.JoinKey {
		t.Fatalf("stored join_key_hash invalid: %q err=%v", storedHash, err)
	}

	// Join errors: invalid key, weak/malformed tokens.
	tokenA := randomRunnerToken(t)
	tokenB := randomRunnerToken(t)
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/join", "", map[string]any{"join_key": "join-aaaaa-aaaaa-aaaaa-aaaaa", "token": tokenA}); rec.Code != http.StatusUnauthorized || decodeErrorCode(t, rec) != "invalid_join_key" {
		t.Fatalf("invalid key status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, weak := range []string{"short", "pdp_runner_123", "pdp_runner_" + strings.Repeat("a", 64), "notprefix_" + strings.Repeat("a1b2c3d4e5", 8)} {
		if rec = env.request(t, http.MethodPost, "/api/v1/runner/join", "", map[string]any{"join_key": issued.JoinKey, "token": weak}); rec.Code != http.StatusBadRequest {
			t.Fatalf("weak token %q status=%d body=%s, want 400", weak, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), weak) {
			t.Fatalf("error echoed weak token: %s", rec.Body.String())
		}
	}

	// Concurrent join with the same key and two different tokens: exactly one wins.
	var wg sync.WaitGroup
	codes := make([]int, 2)
	errCodes := make([]string, 2)
	tokens := []string{tokenA, tokenB}
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			body, _ := json.Marshal(map[string]any{"join_key": issued.JoinKey, "token": tokens[idx]})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/runner/join", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			r := httptest.NewRecorder()
			env.handler.ServeHTTP(r, req)
			codes[idx] = r.Code
			if r.Code != http.StatusOK {
				errCodes[idx] = decodeErrorCode(t, r)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	var winnerToken string
	var loserToken string
	switch {
	case codes[0] == http.StatusOK && codes[1] == http.StatusConflict && errCodes[1] == "join_key_used":
		winnerToken, loserToken = tokenA, tokenB
	case codes[1] == http.StatusOK && codes[0] == http.StatusConflict && errCodes[0] == "join_key_used":
		winnerToken, loserToken = tokenB, tokenA
	default:
		t.Fatalf("concurrent join results = codes:%v errCodes:%v, want one 200 and one 409 join_key_used", codes, errCodes)
	}

	// Lost-response retry: same key + same winning token gives the same 200 answer.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/join", "", map[string]any{"join_key": issued.JoinKey, "token": winnerToken})
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent join status=%d body=%s", rec.Code, rec.Body.String())
	}
	var joined service.JoinRunnerResult
	if err := json.Unmarshal(rec.Body.Bytes(), &joined); err != nil {
		t.Fatalf("decode join result: %v", err)
	}
	if joined.RunnerID != issued.Runner.ID || joined.Name != "office-runner" || joined.Scope != "project:"+strconv.FormatInt(proj.ID, 10) {
		t.Fatalf("unexpected join result: %+v", joined)
	}
	// Another token with the same key -> 409 join_key_used.
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/join", "", map[string]any{"join_key": issued.JoinKey, "token": loserToken}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "join_key_used" {
		t.Fatalf("reused key status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Register with omitted name & scope (project-scoped!) succeeds and reports storage_origin: null.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", winnerToken, map[string]any{
		"os": "linux", "engine_version": "dev", "adapters": []string{"freecad"}, "license_slots": 1,
		"protocol": 1, "version": "0.2.0", "cad_version": "1.0.0",
		"check": map[string]any{"status": "passed", "code": "", "detail": ""},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("register without name/scope status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"storage_origin":null`) {
		t.Fatalf("register missing storage_origin:null: %s", rec.Body.String())
	}
	var regResp registerRunnerResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &regResp); err != nil {
		t.Fatalf("decode register resp: %v", err)
	}
	if regResp.Phase != model.RunnerPhaseReady || regResp.Version != "0.2.0" || regResp.CADVersion != "1.0.0" {
		t.Fatalf("unexpected registered runner: %+v", regResp)
	}
	// Mismatched name or scope is still refused.
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/register", winnerToken, map[string]any{
		"name": "wrong-name", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"}, "license_slots": 1,
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "runner_identity_mismatch" {
		t.Fatalf("mismatched name status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/register", winnerToken, map[string]any{
		"scope": "global", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"}, "license_slots": 1,
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "runner_scope_mismatch" {
		t.Fatalf("mismatched scope status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Invalid check detail > 500 chars -> 400.
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", winnerToken, map[string]any{
		"runner_id": joined.RunnerID,
		"check":     map[string]any{"status": "failed", "code": "freecad_failed", "detail": strings.Repeat("d", 501)},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("oversized check detail status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}

	// Queue a job and verify pending/failed check and wrong protocol block pick.
	rec = env.request(t, http.MethodPost, "/api/v1/repos/"+strconv.FormatInt(repo.ID, 10)+"/jobs", env.token, map[string]any{"commit_sha": commitSHA})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create job status=%d body=%s", rec.Code, rec.Body.String())
	}
	var job model.Job
	_ = json.Unmarshal(rec.Body.Bytes(), &job)

	// Non-admin check request -> 403.
	if rec = env.request(t, http.MethodPost, "/api/v1/runners/"+strconv.FormatInt(joined.RunnerID, 10)+"/check", nonAdminToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin check status=%d, want 403", rec.Code)
	}
	// Admin requests check -> 202, phase=checking, pick returns null, heartbeat returns check_requested:true.
	rec = env.request(t, http.MethodPost, "/api/v1/runners/"+strconv.FormatInt(joined.RunnerID, 10)+"/check", env.token, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("request check status=%d body=%s", rec.Code, rec.Body.String())
	}
	var checked model.Runner
	_ = json.Unmarshal(rec.Body.Bytes(), &checked)
	if checked.Phase != model.RunnerPhaseChecking || checked.Check == nil || checked.Check.Status != model.RunnerCheckPending {
		t.Fatalf("after check request = %+v", checked)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runner/tasks/pick", winnerToken, map[string]any{"runner_id": joined.RunnerID})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"job":null`) {
		t.Fatalf("pick during pending check = %d %s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", winnerToken, map[string]any{"runner_id": joined.RunnerID})
	var hb runnerHeartbeatResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &hb)
	if !hb.CheckRequested {
		t.Fatalf("expected check_requested:true, got %s", rec.Body.String())
	}
	// Failed check clears check_requested, phase=problem, still gets no job.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", winnerToken, map[string]any{
		"runner_id": joined.RunnerID,
		"check":     map[string]any{"status": "failed", "code": "freecad_failed", "detail": "missing binary"},
	})
	_ = json.Unmarshal(rec.Body.Bytes(), &hb)
	if hb.CheckRequested || hb.Phase != model.RunnerPhaseProblem {
		t.Fatalf("after failed check hb = %+v", hb)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runner/tasks/pick", winnerToken, map[string]any{"runner_id": joined.RunnerID})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"job":null`) {
		t.Fatalf("pick during failed check = %d %s", rec.Code, rec.Body.String())
	}
	// Wrong protocol -> phase=update_needed, gets no job.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", winnerToken, map[string]any{
		"os": "linux", "engine_version": "dev", "adapters": []string{"freecad"}, "license_slots": 1,
		"protocol": 99, "check": map[string]any{"status": "passed", "code": "", "detail": ""},
	})
	_ = json.Unmarshal(rec.Body.Bytes(), &regResp)
	if regResp.Phase != model.RunnerPhaseUpdateNeeded {
		t.Fatalf("wrong protocol phase = %q, want update_needed", regResp.Phase)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runner/tasks/pick", winnerToken, map[string]any{"runner_id": joined.RunnerID})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"job":null`) {
		t.Fatalf("pick with wrong protocol = %d %s", rec.Code, rec.Body.String())
	}

	// Restore valid protocol -> picks job, phase=working, current_job populated.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", winnerToken, map[string]any{
		"os": "linux", "engine_version": "dev", "adapters": []string{"freecad"}, "license_slots": 1, "protocol": 1,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("restore protocol status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runner/tasks/pick", winnerToken, map[string]any{"runner_id": joined.RunnerID})
	var picked pickResponseHTTP
	_ = json.Unmarshal(rec.Body.Bytes(), &picked)
	if picked.Job == nil || picked.Job.ID != job.ID {
		t.Fatalf("expected job %d picked, got %s", job.ID, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/runners", env.token, nil)
	var list runnersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if list.RunnerImage != "ghcr.io/parametron-io/parametron-runner:dev" || list.StorageOrigin != nil {
		t.Fatalf("unexpected list metadata: image=%q origin=%v", list.RunnerImage, list.StorageOrigin)
	}
	if len(list.Runners) != 1 || list.Runners[0].Phase != model.RunnerPhaseWorking || list.Runners[0].CurrentJob == nil ||
		list.Runners[0].CurrentJob.ID != job.ID || list.Runners[0].CurrentJob.Project.Slug != "cad" || list.Runners[0].CurrentJob.Repo.Slug != "parts" {
		t.Fatalf("unexpected working runner in list: %+v", list.Runners)
	}

	// Set a pending check request (check_requested=1) so replace must clear it too.
	if rec = env.request(t, http.MethodPost, "/api/v1/runners/"+strconv.FormatInt(joined.RunnerID, 10)+"/check", env.token, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("request check before replace status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Issue a new join key while job is running: old key & credential die immediately,
	// heartbeat and check state are cleared, job is recovered, runner is NOT revoked.
	rec = env.request(t, http.MethodPost, "/api/v1/runners/"+strconv.FormatInt(joined.RunnerID, 10)+"/join-key", env.token, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("replace join key status=%d body=%s", rec.Code, rec.Body.String())
	}
	var replaced service.RunnerJoinKeyIssue
	_ = json.Unmarshal(rec.Body.Bytes(), &replaced)
	if replaced.JoinKey == issued.JoinKey || replaced.Runner.Phase != model.RunnerPhaseWaiting || replaced.Runner.Status != model.RunnerStatusOffline ||
		replaced.Runner.RevokedAt != nil || replaced.Runner.LastHeartbeatAt != "" || replaced.Runner.Check != nil {
		t.Fatalf("unexpected replaced join key response: %+v", replaced)
	}
	var checkStatus, checkCode, checkDetail string
	var checkRequested int
	var lastHB *string
	if err := env.db.QueryRowContext(ctx,
		`SELECT last_heartbeat_at, check_status, check_code, check_detail, check_requested FROM runners WHERE id = ?`,
		joined.RunnerID,
	).Scan(&lastHB, &checkStatus, &checkCode, &checkDetail, &checkRequested); err != nil {
		t.Fatalf("inspect runner after replace: %v", err)
	}
	if lastHB != nil || checkStatus != "" || checkCode != "" || checkDetail != "" || checkRequested != 0 {
		t.Fatalf("runner state not cleared after replace: hb=%v check=%q/%q/%q req=%d", lastHB, checkStatus, checkCode, checkDetail, checkRequested)
	}
	// GET /runners runs ReconcileRunnerStates and must keep the replaced runner offline/waiting.
	rec = env.request(t, http.MethodGet, "/api/v1/runners", env.token, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Runners) != 1 || list.Runners[0].Status != model.RunnerStatusOffline || list.Runners[0].Phase != model.RunnerPhaseWaiting || list.Runners[0].Check != nil {
		t.Fatalf("replaced runner after list reconcile = %+v, want offline/waiting with nil check", list.Runners)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/heartbeat", winnerToken, map[string]any{"runner_id": joined.RunnerID}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old token after replace status=%d, want 401", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/join", "", map[string]any{"join_key": issued.JoinKey, "token": winnerToken}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old key after replace status=%d, want 401", rec.Code)
	}
	reloadedJob, err := env.service.GetJob(ctx, env.user, job.ID)
	if err != nil || reloadedJob.Status != model.JobQueued {
		t.Fatalf("job after replace join key = %+v err=%v, want queued", reloadedJob, err)
	}

	// Expired key -> 410 join_key_expired and phase=join_expired.
	past := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339Nano)
	if _, err := env.db.ExecContext(ctx, `UPDATE runners SET join_expires_at = ? WHERE id = ?`, past, joined.RunnerID); err != nil {
		t.Fatalf("expire join key: %v", err)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/runner/join", "", map[string]any{"join_key": replaced.JoinKey, "token": randomRunnerToken(t)}); rec.Code != http.StatusGone || decodeErrorCode(t, rec) != "join_key_expired" {
		t.Fatalf("expired join status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/runners/"+strconv.FormatInt(joined.RunnerID, 10), env.token, nil)
	var expiredRunner model.Runner
	_ = json.Unmarshal(rec.Body.Bytes(), &expiredRunner)
	if expiredRunner.Phase != model.RunnerPhaseJoinExpired {
		t.Fatalf("expired runner phase = %q, want join_expired", expiredRunner.Phase)
	}

	// Old runner (legacy enrollment with no protocol/check) returns populated phase and still gets jobs.
	legacyEnroll := env.request(t, http.MethodPost, "/api/v1/runners", env.token, map[string]any{
		"name": "legacy-r", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"}, "license_slots": 1, "scope": "global",
	})
	var enrolled model.RunnerEnrollment
	_ = json.Unmarshal(legacyEnroll.Body.Bytes(), &enrolled)
	if enrolled.Runner.Phase != model.RunnerPhaseOffline {
		t.Fatalf("POST /runners phase = %q, want offline", enrolled.Runner.Phase)
	}
	env.request(t, http.MethodPost, "/api/v1/runner/register", enrolled.Token, map[string]any{
		"name": "legacy-r", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"}, "license_slots": 1, "scope": "global",
	})
	pickLegacy := env.request(t, http.MethodPost, "/api/v1/runner/tasks/pick", enrolled.Token, map[string]any{"runner_id": enrolled.Runner.ID})
	var legacyPicked pickResponseHTTP
	_ = json.Unmarshal(pickLegacy.Body.Bytes(), &legacyPicked)
	if legacyPicked.Job == nil || legacyPicked.Job.ID != job.ID {
		t.Fatalf("legacy runner should pick job %d, got %s", job.ID, pickLegacy.Body.String())
	}

	// Remove (revoke) runner: gone from list, GET by id still works, name can be reused, old job history kept.
	if rec = env.request(t, http.MethodPost, "/api/v1/runners/"+strconv.FormatInt(enrolled.Runner.ID, 10)+"/revoke", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/runners", env.token, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	for _, r := range list.Runners {
		if r.ID == enrolled.Runner.ID {
			t.Fatalf("revoked runner still in list: %+v", r)
		}
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/runners/"+strconv.FormatInt(enrolled.Runner.ID, 10), env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("GET revoked runner status=%d", rec.Code)
	}
	// Reuse name of revoked runner, then revoke while waiting -> phase must be offline (not waiting).
	rec = env.request(t, http.MethodPost, "/api/v1/runners/join-keys", env.token, map[string]any{"name": "legacy-r", "project_id": nil})
	if rec.Code != http.StatusCreated {
		t.Fatalf("reuse revoked name status=%d body=%s", rec.Code, rec.Body.String())
	}
	var waitingIssue service.RunnerJoinKeyIssue
	_ = json.Unmarshal(rec.Body.Bytes(), &waitingIssue)
	rec = env.request(t, http.MethodPost, "/api/v1/runners/"+strconv.FormatInt(waitingIssue.Runner.ID, 10)+"/revoke", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke waiting runner status=%d body=%s", rec.Code, rec.Body.String())
	}
	var revokedWaiting model.Runner
	_ = json.Unmarshal(rec.Body.Bytes(), &revokedWaiting)
	if revokedWaiting.Phase != model.RunnerPhaseOffline {
		t.Fatalf("revoked waiting runner response phase = %q, want offline", revokedWaiting.Phase)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/runners/"+strconv.FormatInt(waitingIssue.Runner.ID, 10), env.token, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &revokedWaiting)
	if revokedWaiting.Phase != model.RunnerPhaseOffline {
		t.Fatalf("GET revoked waiting runner phase = %q, want offline", revokedWaiting.Phase)
	}

	// Verify audit entries exist and never contain raw join keys or tokens.
	rows, err := env.db.QueryContext(ctx, `SELECT action, metadata_json FROM audit_events WHERE action IN ('runner.join_key_created', 'runner.joined', 'runner.check_requested')`)
	if err != nil {
		t.Fatalf("query audit events: %v", err)
	}
	defer rows.Close()
	counts := map[string]int{}
	secrets := []string{issued.JoinKey, replaced.JoinKey, tokenA, tokenB}
	for rows.Next() {
		var action, meta string
		if err := rows.Scan(&action, &meta); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		counts[action]++
		for _, secret := range secrets {
			if strings.Contains(meta, secret) {
				t.Fatalf("audit %s leaked secret: %s", action, meta)
			}
		}
	}
	for _, action := range []string{"runner.join_key_created", "runner.joined", "runner.check_requested"} {
		if counts[action] < 1 {
			t.Fatalf("missing audit action %s (counts=%v)", action, counts)
		}
	}
}

func TestRunnerAllPhasesAndPriorityOrder(t *testing.T) {
	now := time.Date(2026, 12, 31, 6, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour).Format(time.RFC3339Nano)
	past := now.Add(-time.Minute).Format(time.RFC3339Nano)
	joined := now.Add(-time.Hour).Format(time.RFC3339Nano)
	protoBad := 99
	protoGood := model.RunnerProtocolVersion
	pending := &model.RunnerCheck{Status: model.RunnerCheckPending}
	failed := &model.RunnerCheck{Status: model.RunnerCheckFailed, Code: model.RunnerCheckCodeFreeCADFailed}
	passed := &model.RunnerCheck{Status: model.RunnerCheckPassed}
	job := &model.RunnerCurrentJob{ID: 1}

	cases := []struct {
		name   string
		runner model.Runner
		want   string
	}{
		{
			name:   "revoked beats waiting",
			runner: model.Runner{JoinExpiresAt: &future, Status: model.RunnerStatusRevoked, Protocol: &protoBad, Check: pending, CurrentJob: job},
			want:   model.RunnerPhaseOffline,
		},
		{
			name:   "revoked beats join_expired",
			runner: model.Runner{JoinExpiresAt: &past, Status: model.RunnerStatusRevoked, Protocol: &protoBad, Check: failed, CurrentJob: job},
			want:   model.RunnerPhaseOffline,
		},
		{
			name:   "revoked_at forces offline even if status is online",
			runner: model.Runner{JoinExpiresAt: &future, Status: model.RunnerStatusOnline, RevokedAt: &past},
			want:   model.RunnerPhaseOffline,
		},
		{
			name:   "waiting beats everything",
			runner: model.Runner{JoinExpiresAt: &future, Status: model.RunnerStatusOffline, Protocol: &protoBad, Check: pending, CurrentJob: job},
			want:   model.RunnerPhaseWaiting,
		},
		{
			name:   "join_expired beats offline/update/check/working",
			runner: model.Runner{JoinExpiresAt: &past, Status: model.RunnerStatusOffline, Protocol: &protoBad, Check: failed, CurrentJob: job},
			want:   model.RunnerPhaseJoinExpired,
		},
		{
			name:   "stale maps to offline and beats update/check/working",
			runner: model.Runner{JoinedAt: &joined, Status: model.RunnerStatusStale, Protocol: &protoBad, Check: pending, CurrentJob: job},
			want:   model.RunnerPhaseOffline,
		},
		{
			name:   "offline beats update/check/working",
			runner: model.Runner{JoinedAt: &joined, Status: model.RunnerStatusOffline, Protocol: &protoBad, Check: failed, CurrentJob: job},
			want:   model.RunnerPhaseOffline,
		},
		{
			name:   "update_needed beats checking/problem/working",
			runner: model.Runner{JoinedAt: &joined, Status: model.RunnerStatusOnline, Protocol: &protoBad, Check: pending, CurrentJob: job},
			want:   model.RunnerPhaseUpdateNeeded,
		},
		{
			name:   "checking beats problem/working",
			runner: model.Runner{JoinedAt: &joined, Status: model.RunnerStatusOnline, Protocol: &protoGood, Check: pending, CurrentJob: job},
			want:   model.RunnerPhaseChecking,
		},
		{
			name:   "problem beats working",
			runner: model.Runner{JoinedAt: &joined, Status: model.RunnerStatusOnline, Protocol: &protoGood, Check: failed, CurrentJob: job},
			want:   model.RunnerPhaseProblem,
		},
		{
			name:   "working when online and healthy with job",
			runner: model.Runner{JoinedAt: &joined, Status: model.RunnerStatusOnline, Protocol: &protoGood, Check: passed, CurrentJob: job},
			want:   model.RunnerPhaseWorking,
		},
		{
			name:   "ready when online and healthy without job",
			runner: model.Runner{JoinedAt: &joined, Status: model.RunnerStatusOnline, Protocol: &protoGood, Check: passed},
			want:   model.RunnerPhaseReady,
		},
		{
			name:   "legacy runner without join_expires_at skips waiting",
			runner: model.Runner{Status: model.RunnerStatusOnline},
			want:   model.RunnerPhaseReady,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := model.ComputeRunnerPhase(tc.runner, now); got != tc.want {
				t.Fatalf("ComputeRunnerPhase = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunnerStorageOriginLocalPathStyleAndVirtualHostS3(t *testing.T) {
	ctx := context.Background()
	fake := s3test.New()
	defer fake.Close()

	makeSvc := func(t *testing.T, signer objstore.URLSigner) *service.Service {
		t.Helper()
		dir := t.TempDir()
		db, err := storage.Open(filepath.Join(dir, "pdm.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		st := store.New(db)
		objects := objstore.NewLocal(filepath.Join(dir, "objects"))
		presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
		return service.NewWithObjectURLSigner(st, filepath.Join(dir, "git"), objects, presigner, signer, nil)
	}

	// Local storage -> nil.
	localSvc := makeSvc(t, nil)
	if origin := localSvc.StorageOrigin(); origin != nil {
		t.Fatalf("local StorageOrigin = %q, want nil", *origin)
	}

	// Path-style S3 with default https port 443.
	pathStore, err := objstore.NewS3(objstore.S3Config{
		Endpoint: "https://files.acme.example", Bucket: "pdm-objects", Region: "us-east-1",
		AccessKeyID: "ak", SecretAccessKey: "sk", PathStyle: true,
	})
	if err != nil {
		t.Fatalf("NewS3 path-style: %v", err)
	}
	pathSvc := makeSvc(t, objstore.NewS3Presigner(pathStore, time.Minute))
	if origin := pathSvc.StorageOrigin(); origin == nil || *origin != "https://files.acme.example:443" {
		t.Fatalf("path-style StorageOrigin = %v, want https://files.acme.example:443", origin)
	}

	// Virtual-host S3 includes bucket host name and port 443.
	vhostStore, err := objstore.NewS3(objstore.S3Config{
		Endpoint: "https://s3.acme.example", Bucket: "pdm-objects", Region: "us-east-1",
		AccessKeyID: "ak", SecretAccessKey: "sk", PathStyle: false,
	})
	if err != nil {
		t.Fatalf("NewS3 virtual-host: %v", err)
	}
	vhostSvc := makeSvc(t, objstore.NewS3Presigner(vhostStore, time.Minute))
	if origin := vhostSvc.StorageOrigin(); origin == nil || *origin != "https://pdm-objects.s3.acme.example:443" {
		t.Fatalf("virtual-host StorageOrigin = %v, want https://pdm-objects.s3.acme.example:443", origin)
	}

	// Custom port S3 (fake server).
	customStore, err := objstore.NewS3(objstore.S3Config{
		Endpoint: fake.URL(), Bucket: "pdm-objects", Region: "us-east-1",
		AccessKeyID: "ak", SecretAccessKey: "sk", PathStyle: true, HTTPClient: fake.HTTP.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3 custom port: %v", err)
	}
	customSvc := makeSvc(t, objstore.NewS3Presigner(customStore, time.Minute))
	if origin := customSvc.StorageOrigin(); origin == nil || *origin != fake.URL() {
		t.Fatalf("custom-port StorageOrigin = %v, want %s", origin, fake.URL())
	}
}

func TestLegacySharedTokenCannotReviveRevokedOrTakeOverJoinKeyRunner(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// Point 1: register with shared token, revoke, then re-register with shared token -> 403 runner_revoked.
	rec := env.request(t, http.MethodPost, "/api/v1/runner/register", env.runnerToken, map[string]any{
		"name": "legacy-shared", "os": "linux", "engine_version": "dev",
		"adapters": []string{"freecad"}, "license_slots": 1, "scope": "global",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("initial legacy register status=%d body=%s", rec.Code, rec.Body.String())
	}
	var legacy model.Runner
	_ = json.Unmarshal(rec.Body.Bytes(), &legacy)

	rec = env.request(t, http.MethodPost, "/api/v1/runners/"+strconv.FormatInt(legacy.ID, 10)+"/revoke", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke legacy runner status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", env.runnerToken, map[string]any{
		"name": "legacy-shared", "os": "linux", "engine_version": "dev",
		"adapters": []string{"freecad"}, "license_slots": 1, "scope": "global",
	})
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "runner_revoked" {
		t.Fatalf("re-register revoked runner with shared token = %d body=%s, want 403 runner_revoked", rec.Code, rec.Body.String())
	}

	// Admin can still reuse the revoked name with a join key.
	rec = env.request(t, http.MethodPost, "/api/v1/runners/join-keys", env.token, map[string]any{
		"name": "legacy-shared", "project_id": nil,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin reuse revoked name via join-key status=%d body=%s", rec.Code, rec.Body.String())
	}
	var issued service.RunnerJoinKeyIssue
	_ = json.Unmarshal(rec.Body.Bytes(), &issued)
	if issued.Runner.Phase != model.RunnerPhaseWaiting {
		t.Fatalf("new join-key runner phase = %q, want waiting", issued.Runner.Phase)
	}

	// Point 2: shared token cannot take over a waiting join-key runner -> 409 runner_exists.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", env.runnerToken, map[string]any{
		"name": "legacy-shared", "os": "linux", "engine_version": "dev",
		"adapters": []string{"freecad"}, "license_slots": 1, "scope": "global",
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "runner_exists" {
		t.Fatalf("shared token over waiting join-key runner = %d body=%s, want 409 runner_exists", rec.Code, rec.Body.String())
	}
	// The waiting runner stays waiting/offline and its join key still works.
	reloaded, err := env.service.GetRunner(ctx, env.user, issued.Runner.ID)
	if err != nil || reloaded.Status != model.RunnerStatusOffline || reloaded.Phase != model.RunnerPhaseWaiting {
		t.Fatalf("waiting runner was modified: %+v err=%v", reloaded, err)
	}
	joinToken := randomRunnerToken(t)
	rec = env.request(t, http.MethodPost, "/api/v1/runner/join", "", map[string]any{
		"join_key": issued.JoinKey, "token": joinToken,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("join after refused shared-token register status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Shared token still cannot take over after the runner has joined.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", env.runnerToken, map[string]any{
		"name": "legacy-shared", "os": "linux", "engine_version": "dev",
		"adapters": []string{"freecad"}, "license_slots": 1, "scope": "global",
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "runner_exists" {
		t.Fatalf("shared token over joined runner = %d body=%s, want 409 runner_exists", rec.Code, rec.Body.String())
	}
	// The joined runner can register with its own token.
	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", joinToken, map[string]any{
		"os": "linux", "engine_version": "dev", "adapters": []string{"freecad"}, "license_slots": 1,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("joined runner self-register status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Shared token also cannot take over a fresh (never-revoked) join-key runner.
	rec = env.request(t, http.MethodPost, "/api/v1/runners/join-keys", env.token, map[string]any{
		"name": "fresh-join-runner", "project_id": nil,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create fresh join-key runner status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/runner/register", env.runnerToken, map[string]any{
		"name": "fresh-join-runner", "os": "linux", "engine_version": "dev",
		"adapters": []string{"freecad"}, "license_slots": 1, "scope": "global",
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "runner_exists" {
		t.Fatalf("shared token over fresh join-key runner = %d body=%s, want 409 runner_exists", rec.Code, rec.Body.String())
	}
}
