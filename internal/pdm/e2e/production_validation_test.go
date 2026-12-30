package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func validationGateEnabled(t *testing.T, envName, description string) {
	t.Helper()
	if strings.TrimSpace(os.Getenv(envName)) != "1" {
		t.Skipf("%s skipped by default; set %s=1 (or run scripts/run_production_validation.py) to enable %s", t.Name(), envName, description)
	}
}

func boundedValidationEnvInt(t *testing.T, envName string, fallback, minimum, maximum int) int {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(envName))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minimum || value > maximum {
		t.Fatalf("invalid %s=%q: must be an integer in %d..%d", envName, raw, minimum, maximum)
	}
	return value
}

func validationHTTP(h *harness, method, path, token string, body any) (int, []byte, http.Header, error) {
	var reader io.Reader
	switch payload := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(payload)
	case string:
		reader = strings.NewReader(payload)
	default:
		encoded, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, nil, fmt.Errorf("marshal request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(context.Background(), method, h.server.URL+path, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Transport: h.server.Client().Transport, Timeout: 60 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return 0, nil, nil, err
	}
	return response.StatusCode, data, response.Header, nil
}

func mustValidationHTTP(t *testing.T, h *harness, method, path, token string, body any, want int) []byte {
	t.Helper()
	status, data, _, err := validationHTTP(h, method, path, token, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if status != want {
		t.Fatalf("%s %s: status=%d want %d body=%s", method, path, status, want, data)
	}
	return data
}

func validationSetupProject(t *testing.T, h *harness, projectSlug, repoSlug string) (model.Project, model.Repository) {
	t.Helper()
	projectBody := mustValidationHTTP(t, h, http.MethodPost, "/api/v1/projects", bootstrapToken, map[string]any{
		"slug": projectSlug, "name": strings.ToUpper(projectSlug[:1]) + projectSlug[1:],
	}, http.StatusCreated)
	var project model.Project
	if err := json.Unmarshal(projectBody, &project); err != nil || project.ID <= 0 {
		t.Fatalf("decode project %s: %+v err=%v", projectSlug, project, err)
	}
	repoBody := mustValidationHTTP(t, h, http.MethodPost, "/api/v1/projects/"+projectSlug+"/repos", bootstrapToken, map[string]any{"slug": repoSlug}, http.StatusCreated)
	var repo model.Repository
	if err := json.Unmarshal(repoBody, &repo); err != nil || repo.ID <= 0 {
		t.Fatalf("decode repo %s: %+v err=%v", repoSlug, repo, err)
	}
	return project, repo
}

func validationMeta() service.RequestMeta {
	return service.RequestMeta{Origin: audit.OriginAPI, IPAddress: "127.0.0.1"}
}

func validationSeedCommit(t *testing.T, h *harness, repoID int64, path string, content []byte) string {
	t.Helper()
	digest := h.uploadObject(t, repoID, content)
	checkout := h.checkout(t, repoID, path)
	result := h.checkin(t, repoID, "", "validation-seed-"+strings.ReplaceAll(path, "/", "-"), []map[string]any{{
		"path": path, "action": "add", "sha256": digest,
	}})
	h.releaseLocks(t, repoID, checkout.LockGroupID)
	if len(result.CommitSHA) != 40 {
		t.Fatalf("seed checkin commit malformed: %+v", result)
	}
	return result.CommitSHA
}

func validationClearNotifications(t *testing.T, h *harness) {
	t.Helper()
	for _, statement := range []string{
		`DELETE FROM notification_deliveries`,
		`DELETE FROM notification_outbox`,
		`DELETE FROM notifications`,
	} {
		if _, err := h.db.ExecContext(context.Background(), statement); err != nil {
			t.Fatalf("clear notifications (%s): %v", statement, err)
		}
	}
}

type validationFailingWebhookTransport struct {
	mu       sync.Mutex
	failures int
	calls    int
	last     service.WebhookDeliveryRequest
}

func (f *validationFailingWebhookTransport) Deliver(ctx context.Context, request service.WebhookDeliveryRequest) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.last = request
	if f.calls <= f.failures {
		return 503, fmt.Errorf("upstream unavailable with secret %s", "load-secret-value")
	}
	return 204, nil
}

func (f *validationFailingWebhookTransport) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func TestLoadSoakValidation(t *testing.T) {
	validationGateEnabled(t, "PARAMETRON_LOAD_SOAK", "bounded load/soak validation")
	workers := boundedValidationEnvInt(t, "PARAMETRON_LOAD_WORKERS", 6, 2, 16)
	iterations := boundedValidationEnvInt(t, "PARAMETRON_LOAD_ITERATIONS", 2, 1, 6)
	jobCount := boundedValidationEnvInt(t, "PARAMETRON_LOAD_JOBS", 8, 2, 32)
	sseClients := boundedValidationEnvInt(t, "PARAMETRON_LOAD_SSE_CLIENTS", 3, 1, 8)

	h := newHarness(t)
	ctx := context.Background()
	project, repo := validationSetupProject(t, h, "load-project", "load-repo")
	h.allowDirectDefaultBranchCheckins(t, "load-project")
	if _, err := h.service.ReplaceTeamMembers(ctx, h.user, "load-project", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{h.user.ID}}, validationMeta()); err != nil {
		t.Fatalf("assign load project owner to mechanical: %v", err)
	}
	repoBase := fmt.Sprintf("/api/v1/repos/%d", repo.ID)
	head := validationSeedCommit(t, h, repo.ID, "load/seed.txt", []byte("seed\n"))
	repoDir := gitstore.BarePath(filepath.Join(h.dataDir, "git"), repo.ID)

	// SQLite lock/queue serialization: bounded concurrent issue creation must
	// yield deterministic unique per-repo numbers and exactly one audit each.
	issueCount := workers * iterations
	type issueResult struct {
		status int
		number int
		err    error
	}
	issueResults := make([]issueResult, issueCount)
	var wg sync.WaitGroup
	for i := 0; i < issueCount; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			status, body, _, err := validationHTTP(h, http.MethodPost, repoBase+"/work-items", bootstrapToken, map[string]any{
				"issue_type": "defect", "title": fmt.Sprintf("Load issue %d", index),
			})
			result := issueResult{status: status, err: err}
			if err == nil && status == http.StatusCreated {
				var issue model.WorkItem
				if decodeErr := json.Unmarshal(body, &issue); decodeErr != nil {
					result.err = decodeErr
				} else {
					result.number = issue.Number
				}
			}
			issueResults[index] = result
		}(i)
	}
	wg.Wait()
	seenNumbers := map[int]bool{}
	for i, result := range issueResults {
		if result.err != nil || result.status != http.StatusCreated || result.number <= 0 {
			t.Fatalf("concurrent issue %d failed: %+v", i, result)
		}
		if seenNumbers[result.number] {
			t.Fatalf("duplicate concurrent issue number %d", result.number)
		}
		seenNumbers[result.number] = true
	}
	for number := 1; number <= issueCount; number++ {
		if !seenNumbers[number] {
			t.Fatalf("missing issue number %d in %+v", number, seenNumbers)
		}
	}
	var issueAudits int
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'issue.opened' AND scope_id = ?`, repo.ID).Scan(&issueAudits); err != nil || issueAudits != issueCount {
		t.Fatalf("issue.opened audit count=%d want=%d err=%v", issueAudits, issueCount, err)
	}

	// Concurrent checkout/check-in with disjoint paths: all checkouts lock
	// unique paths, all check-ins target the same base and serialize/rebase
	// through SQLite, each producing a distinct commit and lock release.
	type workerResult struct {
		path      string
		digest    string
		lockGroup string
		commit    string
		err       error
	}
	allPaths := []string{"load/seed.txt"}
	var headErr error
	for round := 1; round <= iterations; round++ {
		var currentHead string
		currentHead, _, headErr = gitstore.Head(ctx, repoDir, "main")
		if headErr != nil || currentHead == "" {
			t.Fatalf("load head before round %d: %q err=%v", round, currentHead, headErr)
		}
		head = currentHead
		results := make([]workerResult, workers)
		for i := 0; i < workers; i++ {
			path := fmt.Sprintf("load/round-%d/worker-%d.txt", round, i)
			content := []byte(fmt.Sprintf("round=%d worker=%d base=%s\n", round, i, head))
			digest := shaHex(content)
			if _, err := h.objects.Put(ctx, digest, bytes.NewReader(content)); err != nil {
				t.Fatalf("put load object %s: %v", path, err)
			}
			results[i] = workerResult{path: path, digest: digest}
			allPaths = append(allPaths, path)
		}
		// Phase 1: concurrent checkouts on the same base commit.
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				status, body, _, err := validationHTTP(h, http.MethodPost, repoBase+"/checkout", bootstrapToken, map[string]any{
					"scope": "file", "paths": []string{results[index].path},
				})
				if err != nil {
					results[index].err = err
					return
				}
				if status != http.StatusOK {
					results[index].err = fmt.Errorf("checkout status=%d body=%s", status, body)
					return
				}
				var checkout checkoutHTTP
				if err := json.Unmarshal(body, &checkout); err != nil {
					results[index].err = err
					return
				}
				results[index].lockGroup = checkout.LockGroupID
				if checkout.BaseCommitSHA != head || checkout.LockGroupID == "" {
					results[index].err = fmt.Errorf("unexpected checkout %+v want base %s", checkout, head)
				}
			}(i)
		}
		wg.Wait()
		for i, result := range results {
			if result.err != nil {
				t.Fatalf("round %d worker %d checkout: %v", round, i, result.err)
			}
		}
		// Phase 2: concurrent check-ins from the same stale base with disjoint paths.
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(index int) {
				defer wg.Done()
				<-start
				status, body, _, err := validationHTTP(h, http.MethodPost, repoBase+"/checkin", bootstrapToken, map[string]any{
					"base_commit_sha": head, "idempotency_key": fmt.Sprintf("load-round-%d-worker-%d", round, index),
					"changes": []map[string]any{{"path": results[index].path, "action": "add", "sha256": results[index].digest}},
				})
				if err != nil {
					results[index].err = err
					return
				}
				if status != http.StatusOK {
					results[index].err = fmt.Errorf("checkin status=%d body=%s", status, body)
					return
				}
				var checkin checkinHTTP
				if err := json.Unmarshal(body, &checkin); err != nil {
					results[index].err = err
					return
				}
				results[index].commit = checkin.CommitSHA
				if len(checkin.CommitSHA) != 40 || len(checkin.ChangedPaths) != 1 || checkin.ChangedPaths[0] != results[index].path {
					results[index].err = fmt.Errorf("unexpected checkin %+v", checkin)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		commits := map[string]bool{}
		for i, result := range results {
			if result.err != nil {
				t.Fatalf("round %d worker %d checkin: %v", round, i, result.err)
			}
			if commits[result.commit] {
				t.Fatalf("round %d duplicate concurrent checkin commit %s", round, result.commit)
			}
			commits[result.commit] = true
		}
		for i := 0; i < workers; i++ {
			status, body, _, err := validationHTTP(h, http.MethodDelete, repoBase+"/locks/"+results[i].lockGroup, bootstrapToken, nil)
			if err != nil || status != http.StatusOK {
				t.Fatalf("round %d worker %d release lock status=%d err=%v body=%s", round, i, status, err, body)
			}
		}
	}
	treeBody := mustValidationHTTP(t, h, http.MethodGet, repoBase+"/tree?recursive=true&limit=500", bootstrapToken, nil, http.StatusOK)
	var tree model.RepoTreeResult
	if err := json.Unmarshal(treeBody, &tree); err != nil || tree.Total != len(allPaths) {
		t.Fatalf("load tree total=%d want=%d err=%v", tree.Total, len(allPaths), err)
	}
	treePaths := map[string]bool{}
	for _, entry := range tree.Entries {
		treePaths[entry.Path] = true
	}
	for _, path := range allPaths {
		if !treePaths[path] {
			t.Fatalf("load tree missing path %s", path)
		}
	}
	var activeLocks, checkinAudits int
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE repo_id = ?`, repo.ID).Scan(&activeLocks); err != nil || activeLocks != 0 {
		t.Fatalf("load active locks=%d err=%v", activeLocks, err)
	}
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.checkin' AND scope_id = ?`, repo.ID).Scan(&checkinAudits); err != nil || checkinAudits != 1+workers*iterations {
		t.Fatalf("load checkin audits=%d want=%d err=%v", checkinAudits, 1+workers*iterations, err)
	}

	// Notification outbox/webhook retry coverage: bounded attempts, redacted
	// failure evidence, terminal delivered delivery. The issue creator is the
	// bootstrap actor, so add a non-actor recipient to the mechanical team;
	// actor exclusion otherwise leaves no recipient and therefore no delivery.
	validationClearNotifications(t, h)
	webhookRecipient, err := h.store.CreateUser(ctx, "load-webhook-recipient", "load-webhook-recipient@parametron.local", false)
	if err != nil {
		t.Fatalf("create load webhook recipient: %v", err)
	}
	if _, err := h.service.ReplaceTeamMembers(ctx, h.user, "load-project", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{h.user.ID, webhookRecipient.ID}}, validationMeta()); err != nil {
		t.Fatalf("assign load webhook recipient to mechanical: %v", err)
	}
	endpointBody := mustValidationHTTP(t, h, http.MethodPost, "/api/v1/projects/load-project/webhooks", bootstrapToken, map[string]any{
		"slug": "load-hook", "target_type": "webhook", "secret": "load-secret-value",
		"config": map[string]any{"url": "https://hooks.example.test/load"},
	}, http.StatusCreated)
	_ = endpointBody
	transport := &validationFailingWebhookTransport{failures: 2}
	h.service.SetNotificationWebhookTransport(transport)
	t.Cleanup(func() { h.service.SetNotificationWebhookTransport(nil) })
	mustValidationHTTP(t, h, http.MethodPost, repoBase+"/work-items", bootstrapToken, map[string]any{
		"issue_type": "defect", "title": "Load webhook retry issue",
	}, http.StatusCreated)
	t0 := time.Now().UTC().Add(time.Hour)
	first, err := h.service.DispatchNotifications(ctx, t0, 100)
	if err != nil || first.DeliveryFailures < 1 {
		t.Fatalf("load first webhook dispatch = %+v err=%v", first, err)
	}
	if transport.callCount() != 1 {
		t.Fatalf("load webhook first attempts = %d", transport.callCount())
	}
	var deliveryStatus, lastError string
	var attempts int
	if err := h.db.QueryRowContext(ctx, `SELECT status, attempt_count, last_error FROM notification_deliveries WHERE endpoint_id IN (SELECT id FROM webhook_endpoints WHERE slug = 'load-hook')`).
		Scan(&deliveryStatus, &attempts, &lastError); err != nil || deliveryStatus != "pending" || attempts != 1 ||
		strings.Contains(lastError, "load-secret-value") || !strings.Contains(lastError, "[REDACTED]") {
		t.Fatalf("load webhook pending delivery status=%q attempts=%d last_error=%q err=%v", deliveryStatus, attempts, lastError, err)
	}
	// Retry backoff: +10s is premature; +31s is attempt 2 (fails); +91s is attempt 3 (succeeds).
	if premature, err := h.service.DispatchNotifications(ctx, t0.Add(10*time.Second), 100); err != nil || premature.Deliveries != 0 || transport.callCount() != 1 {
		t.Fatalf("load premature retry = %+v err=%v calls=%d", premature, err, transport.callCount())
	}
	second, err := h.service.DispatchNotifications(ctx, t0.Add(31*time.Second), 100)
	if err != nil || second.DeliveryFailures < 1 || transport.callCount() != 2 {
		t.Fatalf("load second webhook dispatch = %+v err=%v calls=%d", second, err, transport.callCount())
	}
	third, err := h.service.DispatchNotifications(ctx, t0.Add(92*time.Second), 100)
	if err != nil || third.DeliveryFailures != 0 || transport.callCount() != 3 {
		t.Fatalf("load third webhook dispatch = %+v err=%v calls=%d", third, err, transport.callCount())
	}
	if err := h.db.QueryRowContext(ctx, `SELECT status, attempt_count FROM notification_deliveries WHERE endpoint_id IN (SELECT id FROM webhook_endpoints WHERE slug = 'load-hook')`).
		Scan(&deliveryStatus, &attempts); err != nil || deliveryStatus != "delivered" || attempts != 3 {
		t.Fatalf("load webhook final delivery status=%q attempts=%d err=%v", deliveryStatus, attempts, err)
	}
	var webhookFailureAudit string
	if err := h.db.QueryRowContext(ctx, `SELECT COALESCE(metadata_json, '') FROM audit_events WHERE action = 'notification.webhook_failed' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project.ID).Scan(&webhookFailureAudit); err != nil {
		t.Fatalf("load webhook failure audit: %v", err)
	}
	if strings.Contains(webhookFailureAudit, "load-secret-value") || strings.Contains(webhookFailureAudit, "hooks.example.test") || !strings.Contains(webhookFailureAudit, `"terminal":false`) {
		t.Fatalf("load webhook failure audit leaked/redaction mismatch: %s", webhookFailureAudit)
	}

	// SSE multi-client fanout across bounded distinct recipients.
	if _, err := h.db.ExecContext(ctx, `DELETE FROM webhook_endpoints`); err != nil {
		t.Fatalf("remove webhook endpoint before SSE: %v", err)
	}
	validationClearNotifications(t, h)
	sseUsers := make([]model.User, sseClients)
	sseTokens := make([]string, sseClients)
	userIDs := make([]int64, sseClients)
	for i := 0; i < sseClients; i++ {
		user, err := h.store.CreateUser(ctx, fmt.Sprintf("load-sse-%d", i), fmt.Sprintf("load-sse-%d@parametron.local", i), false)
		if err != nil {
			t.Fatalf("create SSE user %d: %v", i, err)
		}
		issued, err := h.service.IssueAPIToken(ctx, user, service.CreateAPITokenInput{Name: "load-sse"}, validationMeta())
		if err != nil || issued.Token == "" {
			t.Fatalf("issue SSE token %d: %+v err=%v", i, issued, err)
		}
		sseUsers[i] = user
		sseTokens[i] = issued.Token
		userIDs[i] = user.ID
	}
	if _, err := h.service.ReplaceTeamMembers(ctx, h.user, "load-project", "mechanical", service.ReplaceTeamMembersInput{UserIDs: userIDs}, validationMeta()); err != nil {
		t.Fatalf("assign SSE recipients: %v", err)
	}
	type sseStream struct {
		client *http.Client
		cancel context.CancelFunc
		body   io.ReadCloser
		reader *bufio.Reader
	}
	streams := make([]sseStream, sseClients)
	openStream := func(index int) {
		streamCtx, cancel := context.WithCancel(context.Background())
		request, err := http.NewRequestWithContext(streamCtx, http.MethodGet, h.server.URL+"/api/v1/notifications/stream", nil)
		if err != nil {
			cancel()
			t.Fatalf("build SSE %d request: %v", index, err)
		}
		request.Header.Set("Authorization", "Bearer "+sseTokens[index])
		client := &http.Client{Transport: h.server.Client().Transport}
		response, err := client.Do(request)
		if err != nil {
			cancel()
			t.Fatalf("open SSE %d: %v", index, err)
		}
		if response.StatusCode != http.StatusOK || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
			response.Body.Close()
			cancel()
			t.Fatalf("SSE %d status=%d content-type=%q", index, response.StatusCode, response.Header.Get("Content-Type"))
		}
		reader := bufio.NewReader(response.Body)
		connected := false
		for lineIndex := 0; lineIndex < 4; lineIndex++ {
			line, err := reader.ReadString('\n')
			if err != nil {
				response.Body.Close()
				cancel()
				t.Fatalf("SSE %d handshake read: %v", index, err)
			}
			if strings.HasPrefix(line, ": connected") {
				connected = true
				break
			}
		}
		if !connected {
			response.Body.Close()
			cancel()
			t.Fatalf("SSE %d missing connected handshake", index)
		}
		streams[index] = sseStream{client: client, cancel: cancel, body: response.Body, reader: reader}
	}
	for i := 0; i < sseClients; i++ {
		openStream(i)
	}
	defer func() {
		for _, stream := range streams {
			if stream.cancel != nil {
				stream.cancel()
			}
			if stream.body != nil {
				_ = stream.body.Close()
			}
		}
	}()
	sseResults := make([]model.Notification, sseClients)
	sseErrors := make([]error, sseClients)
	var sseWG sync.WaitGroup
	for i := 0; i < sseClients; i++ {
		sseWG.Add(1)
		go func(index int) {
			defer sseWG.Done()
			deadline := time.Now().Add(8 * time.Second)
			for time.Now().Before(deadline) {
				line, err := streams[index].reader.ReadString('\n')
				if err != nil {
					sseErrors[index] = err
					return
				}
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				var notification model.Notification
				if err := json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data: "))), &notification); err != nil {
					sseErrors[index] = err
					return
				}
				sseResults[index] = notification
				return
			}
			sseErrors[index] = fmt.Errorf("timed out waiting for SSE notification data")
		}(i)
	}
	mustValidationHTTP(t, h, http.MethodPost, repoBase+"/work-items", bootstrapToken, map[string]any{
		"issue_type": "defect", "title": "Load SSE fanout issue",
	}, http.StatusCreated)
	if dispatched, err := h.service.DispatchNotifications(ctx, time.Now().UTC().Add(2*time.Hour), 100); err != nil || dispatched.Notifications < sseClients {
		t.Fatalf("load SSE dispatch = %+v err=%v want notifications>=%d", dispatched, err, sseClients)
	}
	sseWG.Wait()
	for i := 0; i < sseClients; i++ {
		if sseErrors[i] != nil {
			t.Fatalf("SSE client %d error: %v", i, sseErrors[i])
		}
		if sseResults[i].EventType != "issue.opened" || sseResults[i].RecipientUserID != sseUsers[i].ID ||
			sseResults[i].TargetType != "work_item" || sseResults[i].IsRead {
			t.Fatalf("SSE client %d unexpected notification: %+v", i, sseResults[i])
		}
	}

	// Runner/job concurrency: license-slot bounded concurrent picks never
	// duplicate a job and eventually complete every queued job under load.
	runnerSlots := 2
	runnerTokens := make([]string, 0, 2)
	runnerIDs := make([]int64, 0, 2)
	for i := 0; i < 2; i++ {
		runner, err := h.service.RegisterRunner(ctx, runnerToken, service.RunnerRegistrationInput{
			Name: fmt.Sprintf("load-runner-%d", i), OS: "linux", EngineVersion: "dev",
			Adapters: []string{"freecad"}, Capabilities: []string{"engine"}, LicenseSlots: runnerSlots, Scope: "global",
		})
		if err != nil {
			t.Fatalf("register load runner %d: %v", i, err)
		}
		token := runner.RunnerToken
		if token == "" {
			token = runnerToken
		}
		runnerIDs = append(runnerIDs, runner.ID)
		runnerTokens = append(runnerTokens, token)
	}
	jobIDs := make([]int64, jobCount)
	jobErrs := make([]error, jobCount)
	for i := 0; i < jobCount; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			status, body, _, err := validationHTTP(h, http.MethodPost, repoBase+"/jobs", bootstrapToken, map[string]any{
				"commit_sha": head, "required_engine_version": "dev", "required_adapters": []string{"freecad"},
			})
			if err != nil {
				jobErrs[index] = err
				return
			}
			if status != http.StatusCreated {
				jobErrs[index] = fmt.Errorf("status=%d body=%s", status, body)
				return
			}
			var job model.Job
			if err := json.Unmarshal(body, &job); err != nil || job.ID <= 0 {
				jobErrs[index] = fmt.Errorf("decode job: %v", err)
				return
			}
			jobIDs[index] = job.ID
		}(i)
	}
	wg.Wait()
	for i, err := range jobErrs {
		if err != nil {
			t.Fatalf("load create job %d: %v", i, err)
		}
	}
	pickerCount := 4
	var mu sync.Mutex
	picked := map[int64]int{}
	completed := map[int64]int{}
	active := map[int64]int{}
	maxActive := map[int64]int{}
	var pickerErr error
	deadline := time.Now().Add(20 * time.Second)
	for picker := 0; picker < pickerCount; picker++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			for {
				mu.Lock()
				done := len(completed) == jobCount
				hasErr := pickerErr != nil
				mu.Unlock()
				if done || hasErr {
					return
				}
				if time.Now().After(deadline) {
					mu.Lock()
					if pickerErr == nil {
						pickerErr = fmt.Errorf("load runner picker timed out: picked=%d completed=%d", len(picked), len(completed))
					}
					mu.Unlock()
					return
				}
				runnerIndex := (index + len(picked)) % len(runnerIDs)
				pickedResult, err := h.service.PickJob(ctx, runnerIDs[runnerIndex], runnerTokens[runnerIndex], validationMeta())
				if err != nil {
					mu.Lock()
					if pickerErr == nil {
						pickerErr = err
					}
					mu.Unlock()
					return
				}
				if pickedResult.Job == nil {
					time.Sleep(5 * time.Millisecond)
					continue
				}
				jobID := pickedResult.Job.ID
				runnerID := runnerIDs[runnerIndex]
				mu.Lock()
				if picked[jobID] > 0 {
					if pickerErr == nil {
						pickerErr = fmt.Errorf("load job %d picked twice", jobID)
					}
					mu.Unlock()
					return
				}
				picked[jobID] = 1
				active[runnerID]++
				if active[runnerID] > maxActive[runnerID] {
					maxActive[runnerID] = active[runnerID]
				}
				if active[runnerID] > runnerSlots {
					if pickerErr == nil {
						pickerErr = fmt.Errorf("load runner %d exceeded license slots: active=%d", runnerID, active[runnerID])
					}
					mu.Unlock()
					return
				}
				mu.Unlock()
				_, completeErr := h.service.CompleteRunnerJob(ctx, jobID, pickedResult.Job.JobToken, service.JobCompletionInput{
					Status: "failed", ExitCode: 1,
					Failure: &model.JobFailure{Code: "load_failure", Message: "bounded load test failure"},
				}, validationMeta())
				mu.Lock()
				active[runnerID]--
				if completeErr != nil {
					if pickerErr == nil {
						pickerErr = completeErr
					}
				} else {
					completed[jobID]++
				}
				mu.Unlock()
			}
		}(picker)
	}
	wg.Wait()
	if pickerErr != nil {
		t.Fatalf("load runner concurrency: %v", pickerErr)
	}
	if len(completed) != jobCount || len(picked) != jobCount {
		t.Fatalf("load runner completed=%d picked=%d want=%d", len(completed), len(picked), jobCount)
	}
	for jobID, count := range completed {
		if count != 1 {
			t.Fatalf("load job %d completed %d times", jobID, count)
		}
	}
	for _, runnerID := range runnerIDs {
		if maxActive[runnerID] > runnerSlots {
			t.Fatalf("load runner %d max active=%d > slots=%d", runnerID, maxActive[runnerID], runnerSlots)
		}
	}
	var pickedAudits, completedAudits, nonTerminalJobs int
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.picked'`).Scan(&pickedAudits); err != nil || pickedAudits != jobCount {
		t.Fatalf("load job.picked audits=%d want=%d err=%v", pickedAudits, jobCount, err)
	}
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.completed'`).Scan(&completedAudits); err != nil || completedAudits != jobCount {
		t.Fatalf("load job.completed audits=%d want=%d err=%v", completedAudits, jobCount, err)
	}
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE status NOT IN ('failed')`).Scan(&nonTerminalJobs); err != nil || nonTerminalJobs != 0 {
		t.Fatalf("load queued/running jobs remaining=%d err=%v", nonTerminalJobs, err)
	}
}

func TestFailureInjectionValidation(t *testing.T) {
	validationGateEnabled(t, "PARAMETRON_FAILURE_INJECTION", "bounded failure-injection validation")
	h := newHarness(t)
	ctx := context.Background()
	project, repo := validationSetupProject(t, h, "failure-project", "failure-repo")
	repoBase := fmt.Sprintf("/api/v1/repos/%d", repo.ID)
	seedCommit := validationSeedCommit(t, h, repo.ID, "docs/seed.txt", []byte("failure seed\n"))

	// Runner crash/stale job failure injection: heartbeats age, jobs requeue or
	// fail deterministically with token invalidation and audit evidence.
	runner, err := h.service.RegisterRunner(ctx, runnerToken, service.RunnerRegistrationInput{
		Name: "failure-runner", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		Capabilities: []string{"engine"}, LicenseSlots: 1, Scope: "global",
	})
	if err != nil {
		t.Fatalf("register failure runner: %v", err)
	}
	if err := h.service.ConfigureRunnerLifecycle(true, 60*time.Second, 120*time.Second, 30*time.Minute, "requeue"); err != nil {
		t.Fatalf("configure failure lifecycle: %v", err)
	}
	now := time.Now().UTC()
	job, err := h.service.CreateJob(ctx, h.user, repo.ID, service.CreateJobInput{
		CommitSHA: seedCommit, RequiredEngineVersion: "dev", RequiredAdapters: []string{"freecad"},
	}, validationMeta())
	if err != nil {
		t.Fatalf("create failure job: %v", err)
	}
	picked, err := h.service.PickJob(ctx, runner.ID, runnerToken, validationMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != job.ID {
		t.Fatalf("pick failure job = %+v err=%v", picked, err)
	}
	firstToken := picked.Job.JobToken
	if _, err := h.db.ExecContext(ctx, `UPDATE runners SET last_heartbeat_at = ?, state = 'online', status = 'online' WHERE id = ?`,
		now.Add(-70*time.Second).Format(time.RFC3339Nano), runner.ID); err != nil {
		t.Fatalf("age failure runner heartbeat: %v", err)
	}
	recovery, err := h.service.RunRecovery(ctx, service.RecoveryOptions{Now: now, IntentStaleAfter: time.Hour, OrphanGrace: time.Hour})
	if err != nil || recovery.RunnersMarkedStale != 1 || recovery.JobsRequeued != 1 || recovery.JobsFailed != 0 {
		t.Fatalf("crash stale requeue recovery = %+v err=%v", recovery, err)
	}
	requeued, err := h.service.GetJob(ctx, h.user, job.ID)
	if err != nil || requeued.Status != model.JobQueued || requeued.AttemptCount != 1 || requeued.RunnerID != nil {
		t.Fatalf("crash requeued job = %+v err=%v", requeued, err)
	}
	if _, err := h.service.CompleteRunnerJob(ctx, job.ID, firstToken, service.JobCompletionInput{Status: "passed", ExitCode: 0}, validationMeta()); model.Code(err) != "invalid_job_token" {
		t.Fatalf("old job token after crash recovery code = %q", model.Code(err))
	}
	if beat, err := h.service.HeartbeatRunner(ctx, runner.ID, runnerToken); err != nil || beat.Status != model.RunnerStatusOnline {
		t.Fatalf("heartbeat after stale recovery = %+v err=%v", beat, err)
	}
	if err := h.service.ConfigureRunnerLifecycle(true, 60*time.Second, 120*time.Second, 30*time.Minute, "fail"); err != nil {
		t.Fatalf("configure fail policy: %v", err)
	}
	picked, err = h.service.PickJob(ctx, runner.ID, runnerToken, validationMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != job.ID {
		t.Fatalf("pick requeued crash job = %+v err=%v", picked, err)
	}
	secondToken := picked.Job.JobToken
	if _, err := h.db.ExecContext(ctx, `UPDATE runners SET last_heartbeat_at = ?, state = 'online', status = 'online' WHERE id = ?`,
		now.Add(-200*time.Second).Format(time.RFC3339Nano), runner.ID); err != nil {
		t.Fatalf("age failure runner offline: %v", err)
	}
	recovery, err = h.service.RunRecovery(ctx, service.RecoveryOptions{Now: now, IntentStaleAfter: time.Hour, OrphanGrace: time.Hour})
	if err != nil || recovery.RunnersMarkedOffline != 1 || recovery.JobsFailed != 1 || recovery.JobsRequeued != 0 {
		t.Fatalf("offline fail recovery = %+v err=%v", recovery, err)
	}
	failed, err := h.service.GetJob(ctx, h.user, job.ID)
	if err != nil || failed.Status != model.JobFailed || failed.Failure == nil || failed.Failure.Code != "runner_offline" {
		t.Fatalf("crash failed job = %+v err=%v", failed, err)
	}
	if _, err := h.service.CompleteRunnerJob(ctx, job.ID, secondToken, service.JobCompletionInput{Status: "passed", ExitCode: 0}, validationMeta()); model.Code(err) != "invalid_job_token" {
		t.Fatalf("token after offline fail code = %q", model.Code(err))
	}
	var runnerStaleAudits, runnerOfflineAudits, jobRequeuedAudits, jobFailedAudits int
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'runner.stale'`).Scan(&runnerStaleAudits); err != nil || runnerStaleAudits < 1 {
		t.Fatalf("runner.stale audit=%d err=%v", runnerStaleAudits, err)
	}
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'runner.offline'`).Scan(&runnerOfflineAudits); err != nil || runnerOfflineAudits < 1 {
		t.Fatalf("runner.offline audit=%d err=%v", runnerOfflineAudits, err)
	}
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.requeued'`).Scan(&jobRequeuedAudits); err != nil || jobRequeuedAudits < 1 {
		t.Fatalf("job.requeued audit=%d err=%v", jobRequeuedAudits, err)
	}
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.failed'`).Scan(&jobFailedAudits); err != nil || jobFailedAudits < 1 {
		t.Fatalf("job.failed audit=%d err=%v", jobFailedAudits, err)
	}
	// Recovery is idempotent after the runner is offline and the job failed.
	idleRecovery, err := h.service.RunRecovery(ctx, service.RecoveryOptions{Now: now, IntentStaleAfter: 5 * time.Minute, OrphanGrace: 24 * time.Hour})
	if err != nil || idleRecovery.RunnersMarkedOffline != 0 || idleRecovery.JobsFailed != 0 || idleRecovery.JobsRequeued != 0 {
		t.Fatalf("idle recovery = %+v err=%v", idleRecovery, err)
	}

	// Expired locks, stale prepared intent, and orphan object recovery.
	past := now.Add(-time.Hour)
	if _, err := h.store.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: h.user.ID, LockGroupID: "expired-group", Paths: []string{"docs/expired.txt"},
		ExpiresAt: &past, Origin: audit.OriginAPI, Now: past.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("acquire expired lock: %v", err)
	}
	if _, err := h.store.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: h.user.ID, LockGroupID: "intent-group", Paths: []string{"docs/intent.txt"},
		Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("acquire intent lock: %v", err)
	}
	intentChanges := []model.CheckinChange{{Path: "docs/intent.txt", Action: "add", SHA256: shaHex([]byte("intent"))}}
	intentJSON, _ := json.Marshal(intentChanges)
	if err := h.store.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "stale-intent", RepoID: repo.ID, Branch: "main", RequestHash: "hash-stale-intent",
		BaseCommitSHA: "", ChangesJSON: string(intentJSON), Changes: intentChanges,
		ActorID: h.user.ID, Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("create stale intent: %v", err)
	}
	if _, err := h.db.ExecContext(ctx, `UPDATE checkin_intents SET created_at = ?, updated_at = ? WHERE idempotency_key = 'stale-intent'`,
		now.Add(-2*time.Hour).Format(time.RFC3339Nano), now.Add(-2*time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("age stale intent: %v", err)
	}
	orphanContent := []byte("orphan-recovery-content\n")
	orphanDigest := shaHex(orphanContent)
	if _, err := h.objects.Put(ctx, orphanDigest, bytes.NewReader(orphanContent)); err != nil {
		t.Fatalf("put orphan object: %v", err)
	}
	orphanPath := filepath.Join(h.dataDir, "objects", orphanDigest[:2], orphanDigest)
	oldTime := now.Add(-48 * time.Hour)
	if err := os.Chtimes(orphanPath, oldTime, oldTime); err != nil {
		t.Fatalf("age orphan object: %v", err)
	}
	recovery, err = h.service.RunRecovery(ctx, service.RecoveryOptions{Now: now, IntentStaleAfter: 5 * time.Minute, OrphanGrace: 24 * time.Hour})
	if err != nil || recovery.ExpiredLocks < 1 || recovery.IntentsFailed != 1 || recovery.OrphanObjectsDeleted < 1 {
		t.Fatalf("expired lock/intent/orphan recovery = %+v err=%v", recovery, err)
	}
	intent, err := h.store.GetCheckinIntent(ctx, "stale-intent")
	if err != nil || intent.Status != "failed" {
		t.Fatalf("stale intent = %+v err=%v", intent, err)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("orphan object was not deleted: %v", err)
	}
	var expiredLockAudits int
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.lock_expired'`).Scan(&expiredLockAudits); err != nil || expiredLockAudits < 1 {
		t.Fatalf("repo.lock_expired audit=%d err=%v", expiredLockAudits, err)
	}
	var remainingExpiredLocks int
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE path = 'docs/expired.txt'`).Scan(&remainingExpiredLocks); err != nil || remainingExpiredLocks != 0 {
		t.Fatalf("expired locks remaining=%d err=%v", remainingExpiredLocks, err)
	}

	// Corrupt source object: backup fails explicitly without mutating the source
	// or leaving staging state; repairing the object makes backup/verify succeed.
	seedDigest := shaHex([]byte("failure seed\n"))
	objectPath := filepath.Join(h.dataDir, "objects", seedDigest[:2], seedDigest)
	originalObject, err := os.ReadFile(objectPath)
	if err != nil {
		t.Fatalf("read seed object: %v", err)
	}
	if err := os.Chmod(objectPath, 0o644); err != nil {
		t.Fatalf("chmod seed object: %v", err)
	}
	if err := os.WriteFile(objectPath, []byte("corrupted-source-object"), 0o644); err != nil {
		t.Fatalf("corrupt source object: %v", err)
	}
	corruptBackup := filepath.Join(t.TempDir(), "corrupt-source-backup")
	_, err = backup.Create(ctx, backup.CreateOptions{DataDir: h.dataDir, BackupDir: corruptBackup})
	if model.Code(err) != "backup_object_corrupt" {
		t.Fatalf("corrupt source object backup code = %q want backup_object_corrupt (err=%v)", model.Code(err), err)
	}
	if _, statErr := os.Stat(corruptBackup); !os.IsNotExist(statErr) {
		t.Fatalf("failed corrupt backup left destination: %v", statErr)
	}
	if _, statErr := os.Stat(corruptBackup + ".tmp"); !os.IsNotExist(statErr) {
		t.Fatalf("failed corrupt backup left staging: %v", statErr)
	}
	failureAudit, err := os.ReadFile(corruptBackup + ".audit.jsonl")
	if err != nil || !strings.Contains(string(failureAudit), `"action":"backup.failed"`) || !strings.Contains(string(failureAudit), "backup_object_corrupt") {
		t.Fatalf("corrupt backup failure audit = %q err=%v", failureAudit, err)
	}
	if current, err := os.ReadFile(objectPath); err != nil || string(current) != "corrupted-source-object" {
		t.Fatalf("failed backup mutated source object: %q err=%v", current, err)
	}
	if err := os.WriteFile(objectPath, originalObject, 0o644); err != nil {
		t.Fatalf("repair source object: %v", err)
	}
	// Stale staging from an interrupted backup is cleared and promotion succeeds.
	baseBackup := filepath.Join(t.TempDir(), "base-backup")
	if err := os.MkdirAll(baseBackup+".tmp", 0o755); err != nil {
		t.Fatalf("create stale backup staging: %v", err)
	}
	if err := os.WriteFile(filepath.Join(baseBackup+".tmp", "stale"), []byte("stale"), 0o644); err != nil {
		t.Fatalf("write stale staging file: %v", err)
	}
	if _, err := backup.Create(ctx, backup.CreateOptions{DataDir: h.dataDir, BackupDir: baseBackup}); err != nil {
		t.Fatalf("backup after source repair/stale staging: %v", err)
	}
	if _, err := os.Stat(baseBackup + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("stale backup staging remains: %v", err)
	}
	if verified, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: baseBackup}); err != nil || !verified.Valid {
		t.Fatalf("verify repaired backup = %+v err=%v", verified, err)
	}
	// Backup write failure (simulated disk-full/unwritable destination parent).
	writeFailureParent := t.TempDir()
	writeFailureBackup := filepath.Join(writeFailureParent, "backup")
	if err := os.MkdirAll(writeFailureBackup, 0o755); err != nil {
		t.Fatalf("create write-failure backup destination: %v", err)
	}
	if err := os.Chmod(writeFailureParent, 0o555); err != nil {
		t.Fatalf("mark backup parent read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(writeFailureParent, 0o755) })
	_, err = backup.Create(ctx, backup.CreateOptions{DataDir: h.dataDir, BackupDir: writeFailureBackup})
	if os.Geteuid() != 0 {
		if model.Code(err) != "backup_write_failed" {
			t.Fatalf("write failure backup code = %q want backup_write_failed (err=%v)", model.Code(err), err)
		}
	} else if err != nil {
		t.Fatalf("root write failure simulation unexpected error: %v", err)
	}

	// Interrupted/corrupted restore: fail without touching target or leaving
	// staging, audit failure receipt, then recover with a fresh valid backup.
	manifestData, err := os.ReadFile(filepath.Join(baseBackup, backup.ManifestFile))
	if err != nil {
		t.Fatalf("read backup manifest: %v", err)
	}
	var manifest struct {
		Objects []struct {
			Path   string `json:"path"`
			SHA256 string `json:"sha256"`
		} `json:"objects"`
	}
	if err := json.Unmarshal(manifestData, &manifest); err != nil || len(manifest.Objects) == 0 {
		t.Fatalf("decode backup manifest: %+v err=%v", manifest, err)
	}
	corruptBackupDir := filepath.Join(t.TempDir(), "corrupted-backup")
	if err := copyValidationDirectory(baseBackup, corruptBackupDir); err != nil {
		t.Fatalf("copy backup for corruption: %v", err)
	}
	if err := os.WriteFile(filepath.Join(corruptBackupDir, filepath.FromSlash(manifest.Objects[0].Path)), []byte("corrupted-backup-object"), 0o644); err != nil {
		t.Fatalf("corrupt backup object: %v", err)
	}
	target := filepath.Join(t.TempDir(), "restore-target")
	_, err = backup.Restore(ctx, backup.RestoreOptions{BackupDir: corruptBackupDir, DataDir: target})
	if model.Code(err) != "backup_object_corrupt" {
		t.Fatalf("interrupted restore code = %q want backup_object_corrupt (err=%v)", model.Code(err), err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("failed restore created target: %v", statErr)
	}
	if _, statErr := os.Stat(target + ".restore-staging"); !os.IsNotExist(statErr) {
		t.Fatalf("failed restore left staging: %v", statErr)
	}
	restoreSidecar := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+".restore-audit.jsonl")
	sidecar, err := os.ReadFile(restoreSidecar)
	if err != nil || !strings.Contains(string(sidecar), `"action":"restore.failed"`) || !strings.Contains(string(sidecar), "backup_object_corrupt") {
		t.Fatalf("restore failure audit sidecar = %q err=%v", sidecar, err)
	}
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: baseBackup, DataDir: target}); err != nil {
		t.Fatalf("restore retry after failure: %v", err)
	}
	restoredDB, err := storage.Open(filepath.Join(target, "pdm.db"))
	if err != nil {
		t.Fatalf("open restored failure-injection DB: %v", err)
	}
	defer restoredDB.Close()
	var restoredProjectCount, restoredRestoreAudit int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE slug = ?`, project.Slug).Scan(&restoredProjectCount); err != nil || restoredProjectCount != 1 {
		t.Fatalf("restored failure project count=%d err=%v", restoredProjectCount, err)
	}
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'restore.completed'`).Scan(&restoredRestoreAudit); err != nil || restoredRestoreAudit != 1 {
		t.Fatalf("restored failure restore audit=%d err=%v", restoredRestoreAudit, err)
	}

	// Corrupt source database: explicit backup failure and failure audit.
	corruptDataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corruptDataDir, "pdm.db"), []byte("not-a-sqlite-database"), 0o644); err != nil {
		t.Fatalf("write corrupt DB: %v", err)
	}
	corruptDBBackup := filepath.Join(t.TempDir(), "corrupt-db-backup")
	_, err = backup.Create(ctx, backup.CreateOptions{DataDir: corruptDataDir, BackupDir: corruptDBBackup})
	if code := model.Code(err); code != "backup_database_corrupt" && code != "backup_database_snapshot_failed" {
		t.Fatalf("corrupt DB backup code = %q err=%v", code, err)
	}
	corruptDBAudit, err := os.ReadFile(corruptDBBackup + ".audit.jsonl")
	if err != nil || !strings.Contains(string(corruptDBAudit), `"action":"backup.failed"`) {
		t.Fatalf("corrupt DB failure audit = %q err=%v", corruptDBAudit, err)
	}
	if _, statErr := os.Stat(corruptDBBackup); !os.IsNotExist(statErr) {
		t.Fatalf("failed corrupt DB backup left destination: %v", statErr)
	}
	_ = repoBase
}

func copyValidationDirectory(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}
