package service_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/keyring"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func newServerWebhookFixture(t *testing.T) (fixture, model.User, model.User, model.User, model.Project, model.Repository, string) {
	t.Helper()
	fx, owner, _, _, carol, _, project, repo, _ := prFixture(t)
	keyPath := filepath.Join(filepath.Dir(fx.gitRoot), "notification.key")
	kr, err := keyring.LoadOrCreate(keyPath)
	if err != nil {
		t.Fatalf("load notification key: %v", err)
	}
	fx.service = service.NewWithObjectURLSignerAndNotificationKeyring(fx.store, fx.gitRoot, fx.objects, fx.presigner, nil, kr)
	return fx, owner, carol, fx.user, project, repo, keyPath
}

func createServerTestWebhook(t *testing.T, fx fixture, admin model.User, events []string, secret string) model.ServerWebhook {
	t.Helper()
	webhook, err := fx.service.CreateAdminWebhook(context.Background(), admin, service.CreateAdminWebhookInput{
		Name: "Ops server hook", URL: "https://hooks.example.test/server?token=url-token-secret",
		Events: events, Secret: secret,
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateAdminWebhook: %v", err)
	}
	return webhook
}

func latestServerWebhook(t *testing.T, fx fixture, admin model.User, id int64) model.ServerWebhook {
	t.Helper()
	list, err := fx.service.ListAdminWebhooks(context.Background(), admin)
	if err != nil {
		t.Fatalf("ListAdminWebhooks: %v", err)
	}
	for _, webhook := range list.Webhooks {
		if webhook.ID == id {
			return webhook
		}
	}
	t.Fatalf("webhook %d not found in %+v", id, list.Webhooks)
	return model.ServerWebhook{}
}

func waitForCondition(t *testing.T, timeout time.Duration, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func waitFakeWebhookCalls(t *testing.T, fake *fakeWebhookTransport, want int, timeout time.Duration) {
	t.Helper()
	waitForCondition(t, timeout, fmt.Sprintf("webhook calls = %d", want), func() bool { return fake.count() >= want })
}

func waitServerDeliveriesIdle(t *testing.T, fx fixture, timeout time.Duration) {
	t.Helper()
	waitForCondition(t, timeout, "server webhook deliveries idle", func() bool {
		var pending int
		if err := fx.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM server_webhook_deliveries WHERE status = 'pending'`).Scan(&pending); err != nil {
			return false
		}
		return pending == 0
	})
}

func TestAdminServerWebhooksCRUDValidationSecretRedactionAndAudit(t *testing.T) {
	fx, _, _, admin, _, _, _ := newServerWebhookFixture(t)
	ctx := context.Background()

	// Non-admin is rejected.
	nonAdmin := rbacUser(t, fx, "hook-nonadmin")
	if _, err := fx.service.ListAdminWebhooks(ctx, nonAdmin); model.Code(err) != "forbidden" {
		t.Fatalf("non-admin list code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateAdminWebhook(ctx, nonAdmin, service.CreateAdminWebhookInput{
		Name: "x", URL: "https://hooks.example.test/x", Events: []string{"pr.opened"},
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("non-admin create code = %q", model.Code(err))
	}

	// Validation.
	invalidEventsCases := [][]string{nil, {}, {"unknown.event"}, {"pr.opened", "bogus"}}
	for _, events := range invalidEventsCases {
		if _, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
			Name: "validate", URL: "https://hooks.example.test/v", Events: events,
		}, apiMeta()); model.Code(err) != "invalid_events" {
			t.Fatalf("events %v code = %q, want invalid_events", events, model.Code(err))
		}
	}
	if _, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
		Name: strings.Repeat("a", 81), URL: "https://hooks.example.test/v", Events: []string{"pr.opened"},
	}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("long name code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
		Name: "", URL: "https://hooks.example.test/v", Events: []string{"pr.opened"},
	}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("empty name code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
		Name: "bad url", URL: "http://hooks.example.test/v", Events: []string{"pr.opened"},
	}, apiMeta()); model.Code(err) != "invalid_webhook_endpoint" {
		t.Fatalf("http url code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
		Name: "bad target", URL: "https://127.0.0.1/v", Events: []string{"pr.opened"},
	}, apiMeta()); model.Code(err) != "invalid_webhook_endpoint" {
		t.Fatalf("private url code = %q", model.Code(err))
	}

	secret := "server-webhook-secret-value"
	webhook := createServerTestWebhook(t, fx, admin, []string{"pr.opened", "job.failed", "pr.opened"}, secret)
	if webhook.ID == 0 || webhook.Name != "Ops server hook" || webhook.URL != "https://hooks.example.test/server?token=url-token-secret" ||
		!webhook.Enabled || !webhook.HasSecret || webhook.LastDelivery != nil ||
		len(webhook.Events) != 2 || webhook.Events[0] != "job.failed" || webhook.Events[1] != "pr.opened" {
		t.Fatalf("created webhook = %+v", webhook)
	}
	encoded, _ := json.Marshal(webhook)
	if strings.Contains(string(encoded), secret) || strings.Contains(string(encoded), "secret_encrypted") ||
		strings.Contains(string(encoded), `"secret"`) || strings.Contains(string(encoded), `"created_at"`) {
		t.Fatalf("created response leaked/changed fields: %s", encoded)
	}
	var urlEnc, secretEnc string
	if err := fx.db.QueryRowContext(ctx, `SELECT url_encrypted, secret_encrypted FROM server_webhooks WHERE id = ?`, webhook.ID).
		Scan(&urlEnc, &secretEnc); err != nil {
		t.Fatalf("load encrypted columns: %v", err)
	}
	if (!strings.HasPrefix(urlEnc, "v1:") && !strings.HasPrefix(urlEnc, "v2:")) ||
		(!strings.HasPrefix(secretEnc, "v1:") && !strings.HasPrefix(secretEnc, "v2:")) ||
		strings.Contains(urlEnc, "hooks.example.test") || strings.Contains(urlEnc, "url-token-secret") {
		t.Fatalf("url not encrypted at rest: %q", urlEnc)
	}
	if strings.Contains(secretEnc, secret) {
		t.Fatal("secret not encrypted at rest")
	}

	// PATCH without secret keeps it; null removes it; string rotates it.
	name := "Updated hook"
	updated, err := fx.service.UpdateAdminWebhook(ctx, admin, webhook.ID, service.UpdateAdminWebhookInput{Name: &name}, apiMeta())
	if err != nil || updated.Name != "Updated hook" || !updated.HasSecret {
		t.Fatalf("patch name = %+v err=%v", updated, err)
	}
	updated, err = fx.service.UpdateAdminWebhook(ctx, admin, webhook.ID, service.UpdateAdminWebhookInput{SecretSet: true, Secret: nil}, apiMeta())
	if err != nil || updated.HasSecret {
		t.Fatalf("patch secret null = %+v err=%v", updated, err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT secret_encrypted FROM server_webhooks WHERE id = ?`, webhook.ID).Scan(&secretEnc); err != nil || secretEnc != "" {
		t.Fatalf("secret not cleared: %q err=%v", secretEnc, err)
	}
	newSecret := "rotated-secret-value"
	updated, err = fx.service.UpdateAdminWebhook(ctx, admin, webhook.ID, service.UpdateAdminWebhookInput{SecretSet: true, Secret: &newSecret}, apiMeta())
	if err != nil || !updated.HasSecret {
		t.Fatalf("patch secret rotate = %+v err=%v", updated, err)
	}
	events := []string{"issue.opened"}
	updated, err = fx.service.UpdateAdminWebhook(ctx, admin, webhook.ID, service.UpdateAdminWebhookInput{Events: &events}, apiMeta())
	if err != nil || len(updated.Events) != 1 || updated.Events[0] != "issue.opened" {
		t.Fatalf("patch events = %+v err=%v", updated, err)
	}
	if _, err := fx.service.UpdateAdminWebhook(ctx, admin, webhook.ID, service.UpdateAdminWebhookInput{}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("empty patch code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateAdminWebhook(ctx, nonAdmin, webhook.ID, service.UpdateAdminWebhookInput{Name: &name}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("non-admin update code = %q", model.Code(err))
	}

	// List and delete.
	list, err := fx.service.ListAdminWebhooks(ctx, admin)
	if err != nil || len(list.Webhooks) != 1 || list.Webhooks[0].URL != webhook.URL {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	deleted, err := fx.service.DeleteAdminWebhook(ctx, admin, webhook.ID, apiMeta())
	if err != nil || deleted.ID != webhook.ID || deleted.HasSecret != true {
		t.Fatalf("delete = %+v err=%v", deleted, err)
	}
	if _, err := fx.service.DeleteAdminWebhook(ctx, admin, webhook.ID, apiMeta()); model.Code(err) != "not_found" {
		t.Fatalf("delete missing code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateAdminWebhook(ctx, admin, 99999, service.UpdateAdminWebhookInput{Name: &name}, apiMeta()); model.Code(err) != "not_found" {
		t.Fatalf("update missing code = %q", model.Code(err))
	}

	// Audits carry the acting admin and no URL/secret values.
	for _, action := range []string{"server.webhook_created", "server.webhook_updated", "server.webhook_deleted"} {
		var count int
		var actorID int64
		if err := fx.db.QueryRowContext(ctx,
			`SELECT COUNT(*), COALESCE(MAX(actor_id), 0) FROM audit_events WHERE action = ?`, action,
		).Scan(&count, &actorID); err != nil || count == 0 || actorID != admin.ID {
			t.Fatalf("audit %s count=%d actor=%d err=%v", action, count, actorID, err)
		}
	}
	rows, err := fx.db.QueryContext(ctx, `SELECT metadata_json FROM audit_events WHERE action LIKE 'server.webhook_%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var metadata string
		if err := rows.Scan(&metadata); err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{secret, newSecret, "url-token-secret", "hooks.example.test"} {
			if strings.Contains(metadata, forbidden) {
				t.Fatalf("audit metadata leaked %q: %s", forbidden, metadata)
			}
		}
	}
}

func TestServerWebhookEventsEveryProjectPrivateAndWithoutRules(t *testing.T) {
	fx, owner, carol, admin, _, repo, _ := newServerWebhookFixture(t)
	ctx := context.Background()
	webhook := createServerTestWebhook(t, fx, admin,
		[]string{"pr.opened", "pr.merged", "issue.opened", "job.failed"}, "all-events-secret")
	fake := &fakeWebhookTransport{}
	fx.service.SetNotificationWebhookTransport(fake)

	// No project notification endpoints and no .parametron notification rules
	// are required: the project is private and has no project webhook endpoints.
	var projectEndpoints int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM webhook_endpoints`).Scan(&projectEndpoints); err != nil || projectEndpoints != 0 {
		t.Fatalf("project endpoints=%d err=%v", projectEndpoints, err)
	}

	issue, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "Private issue title", Body: "SECRET-ISSUE-BODY docs/private-file.txt",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	pr := openFeaturePR(t, fx, owner, repo.ID, "server-hook-feature", "server-hook-pr", "docs/private-pr.txt", []byte("SECRET-PR-CONTENT\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve PR: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("ReleasePullRequest: %v", err)
	}
	jobRepo := setupTaskRepo(t, fx)
	commit := seedRepoFiles(t, fx, jobRepo.ID, "server-hook-job-seed", map[string][]byte{"prm.project.json": []byte(`{"version":"1.0"}`), "secret/file.txt": []byte("SECRET-JOB-FILE\n")})
	job := createTestJob(t, fx, jobRepo.ID, service.CreateJobInput{CommitSHA: commit})
	runner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "hook-runner", OS: "linux", EngineVersion: "1.0", Adapters: []string{"freecad"}, LicenseSlots: 1, Scope: "global",
	})
	picked, err := fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != job.ID {
		t.Fatalf("pick job = %+v err=%v", picked, err)
	}
	if _, err := fx.service.CompleteRunnerJob(ctx, job.ID, picked.Job.JobToken, service.JobCompletionInput{
		Status: "failed", ExitCode: 3, Failure: &model.JobFailure{Code: "engine_exit_nonzero", Message: "SECRET-JOB-LOG", LogTail: "SECRET-LOG-TAIL"},
	}, apiMeta()); err != nil {
		t.Fatalf("CompleteRunnerJob failed: %v", err)
	}

	result, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(time.Minute), 100)
	if err != nil {
		t.Fatalf("DispatchNotifications: %v", err)
	}
	if result.Deliveries != 4 || result.DeliveryFailures != 0 {
		t.Fatalf("dispatch = %+v", result)
	}
	waitFakeWebhookCalls(t, fake, 4, 5*time.Second)
	waitServerDeliveriesIdle(t, fx, 5*time.Second)
	byEvent := map[string]service.WebhookDeliveryRequest{}
	for i := 0; i < fake.count(); i++ {
		request := fake.requestAt(i)
		byEvent[request.Headers["X-Parametron-Event"]] = request
	}
	for _, event := range []string{"issue.opened", "pr.opened", "pr.merged", "job.failed"} {
		if _, ok := byEvent[event]; !ok {
			t.Fatalf("missing %s delivery; events=%v", event, byEvent)
		}
	}
	requests := []service.WebhookDeliveryRequest{byEvent["issue.opened"], byEvent["pr.opened"], byEvent["pr.merged"], byEvent["job.failed"]}
	for _, request := range requests {
		if request.Headers["Content-Type"] != "application/json" || request.Headers["User-Agent"] != "parametron-pdm" ||
			request.Headers["X-Parametron-Delivery"] == "" || request.Headers["X-Parametron-Timestamp"] == "" {
			t.Fatalf("headers = %+v", request.Headers)
		}
		mac := hmac.New(sha256.New, []byte("all-events-secret"))
		_, _ = mac.Write([]byte(request.Headers["X-Parametron-Timestamp"] + "." + string(request.Body)))
		if request.Headers["X-Parametron-Signature"] != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Fatalf("bad signature headers=%+v body=%s", request.Headers, request.Body)
		}
		body := string(request.Body)
		for _, forbidden := range []string{"all-events-secret", "url-token-secret", "hooks.example.test", "SECRET-ISSUE-BODY", "SECRET-PR-CONTENT", "SECRET-JOB-FILE", "SECRET-JOB-LOG", "SECRET-LOG-TAIL", "docs/private", "secret/file.txt"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("payload leaked %q: %s", forbidden, body)
			}
		}
	}
	var issuePayload, prPayload, mergedPayload, jobPayload map[string]any
	_ = json.Unmarshal(byEvent["issue.opened"].Body, &issuePayload)
	_ = json.Unmarshal(byEvent["pr.opened"].Body, &prPayload)
	_ = json.Unmarshal(byEvent["pr.merged"].Body, &mergedPayload)
	_ = json.Unmarshal(byEvent["job.failed"].Body, &jobPayload)
	if issuePayload["project_slug"] != "work" || issuePayload["repo_slug"] != "part-x" ||
		issuePayload["work_item_number"] != float64(issue.Number) || issuePayload["title"] != "Private issue title" ||
		issuePayload["actor_username"] != owner.Username {
		t.Fatalf("issue payload = %+v", issuePayload)
	}
	if prPayload["title"] != "PR server-hook-feature" || mergedPayload["title"] != "PR server-hook-feature" ||
		mergedPayload["actor_username"] != owner.Username || jobPayload["event_type"] != "job.failed" ||
		jobPayload["project_slug"] != "project-a" || jobPayload["title"] != "engine" {
		t.Fatalf("other payloads pr=%+v merged=%+v job=%+v", prPayload, mergedPayload, jobPayload)
	}
	detail := latestServerWebhook(t, fx, admin, webhook.ID)
	if detail.LastDelivery == nil || detail.LastDelivery.Status != "delivered" || detail.LastDelivery.Error != nil || detail.LastDelivery.At == "" {
		t.Fatalf("last delivery = %+v", detail.LastDelivery)
	}
	// A second dispatch never sends the same events again.
	result, err = fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(2*time.Minute), 100)
	if err != nil || result.Deliveries != 0 || fake.count() != 4 {
		t.Fatalf("second dispatch = %+v err=%v calls=%d", result, err, fake.count())
	}
	var deliveredMetadata string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'server.webhook_delivered' ORDER BY id DESC LIMIT 1`).Scan(&deliveredMetadata); err != nil {
		t.Fatalf("delivered audit: %v", err)
	}
	if !strings.Contains(deliveredMetadata, `"name":"Ops server hook"`) {
		t.Fatalf("delivered audit missing webhook name: %s", deliveredMetadata)
	}
}

func TestServerWebhookOffOnAndDisabledTest(t *testing.T) {
	fx, owner, _, admin, _, repo, _ := newServerWebhookFixture(t)
	ctx := context.Background()
	webhook := createServerTestWebhook(t, fx, admin, []string{"issue.opened"}, "on-off-secret")
	fake := &fakeWebhookTransport{}
	fx.service.SetNotificationWebhookTransport(fake)
	if _, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "waiting issue"}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_webhook_deliveries WHERE webhook_id = ? AND status = 'pending'`, webhook.ID).Scan(&pending); err != nil || pending != 1 {
		t.Fatalf("pending deliveries=%d err=%v", pending, err)
	}
	detail := latestServerWebhook(t, fx, admin, webhook.ID)
	if detail.LastDelivery == nil || detail.LastDelivery.Status != "waiting" {
		t.Fatalf("last delivery waiting = %+v", detail.LastDelivery)
	}
	disabled := false
	if _, err := fx.service.UpdateAdminWebhook(ctx, admin, webhook.ID, service.UpdateAdminWebhookInput{Enabled: &disabled}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_webhook_deliveries WHERE webhook_id = ? AND status = 'pending'`, webhook.ID).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending after disable=%d err=%v", pending, err)
	}
	if _, err := fx.service.TestAdminWebhook(ctx, admin, webhook.ID, apiMeta()); model.Code(err) != "webhook_disabled" {
		t.Fatalf("disabled test code = %q, want webhook_disabled", model.Code(err))
	}
	if _, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(time.Minute), 100); err != nil || fake.count() != 0 {
		t.Fatalf("disabled dispatch err=%v calls=%d", err, fake.count())
	}
	enabled := true
	if _, err := fx.service.UpdateAdminWebhook(ctx, admin, webhook.ID, service.UpdateAdminWebhookInput{Enabled: &enabled}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(2*time.Minute), 100); err != nil || fake.count() != 0 {
		t.Fatalf("re-enabled old waiting dispatch err=%v calls=%d", err, fake.count())
	}
	if _, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "new issue"}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(3*time.Minute), 100); err != nil {
		t.Fatalf("new event dispatch err=%v", err)
	}
	waitFakeWebhookCalls(t, fake, 1, 5*time.Second)
	waitServerDeliveriesIdle(t, fx, 5*time.Second)
}

func TestServerWebhookRestartWhileMessageWaitsDeliversOnce(t *testing.T) {
	fx, owner, _, admin, _, repo, keyPath := newServerWebhookFixture(t)
	ctx := context.Background()
	webhook := createServerTestWebhook(t, fx, admin, []string{"issue.opened"}, "restart-secret")
	fake1 := &fakeWebhookTransport{}
	fx.service.SetNotificationWebhookTransport(fake1)
	if _, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "restart issue"}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	if fake1.count() != 0 {
		t.Fatalf("event delivery was synchronous: %d", fake1.count())
	}
	if detail := latestServerWebhook(t, fx, admin, webhook.ID); detail.LastDelivery == nil || detail.LastDelivery.Status != "waiting" {
		t.Fatalf("pre-restart last delivery = %+v", detail.LastDelivery)
	}
	kr, err := keyring.LoadExisting(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	restarted := service.NewWithObjectURLSignerAndNotificationKeyring(fx.store, fx.gitRoot, fx.objects, fx.presigner, nil, kr)
	fake2 := &fakeWebhookTransport{}
	restarted.SetNotificationWebhookTransport(fake2)
	if detail := latestServerWebhook(t, fixture{service: restarted, store: fx.store, db: fx.db}, admin, webhook.ID); detail.LastDelivery == nil || detail.LastDelivery.Status != "waiting" {
		t.Fatalf("restarted last delivery = %+v", detail.LastDelivery)
	}
	result, err := restarted.DispatchNotifications(ctx, time.Now().UTC().Add(time.Minute), 100)
	if err != nil || result.Deliveries != 1 {
		t.Fatalf("restart dispatch = %+v err=%v", result, err)
	}
	waitFakeWebhookCalls(t, fake2, 1, 5*time.Second)
	waitServerDeliveriesIdle(t, fx, 5*time.Second)
	if _, err := restarted.DispatchNotifications(ctx, time.Now().UTC().Add(2*time.Minute), 100); err != nil || fake2.count() != 1 {
		t.Fatalf("duplicate after restart err=%v calls=%d", err, fake2.count())
	}
	if detail := latestServerWebhook(t, fixture{service: restarted, store: fx.store, db: fx.db}, admin, webhook.ID); detail.LastDelivery == nil || detail.LastDelivery.Status != "delivered" {
		t.Fatalf("restarted delivered last = %+v", detail.LastDelivery)
	}
}

func TestServerWebhookInterruptedMergeDeliversMergedOnce(t *testing.T) {
	fx, owner, carol, admin, _, repo, _ := newServerWebhookFixture(t)
	ctx := context.Background()
	webhook := createServerTestWebhook(t, fx, admin, []string{"pr.merged"}, "merge-secret")
	fake := &fakeWebhookTransport{}
	fx.service.SetNotificationWebhookTransport(fake)
	pr := openFeaturePR(t, fx, owner, repo.ID, "hook-merge-branch", "hook-merge-pr", "docs/hook-merge.txt", []byte("merge\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	installCrashAt(t, fx, "after_workflow")
	releasePullRequestExpectingCrash(t, fx, owner, repo.ID, pr.Number)
	service.SetMergeCrashHookForTest(fx.service, nil)
	runMergeRecovery(t, fx, time.Now().UTC().Add(2*time.Minute), time.Hour)
	var events, deliveries int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_webhook_events WHERE event_type = 'pr.merged'`).Scan(&events); err != nil || events != 1 {
		t.Fatalf("merged events=%d err=%v", events, err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_webhook_deliveries WHERE webhook_id = ? AND event_type = 'pr.merged'`, webhook.ID).Scan(&deliveries); err != nil || deliveries != 1 {
		t.Fatalf("merged deliveries=%d err=%v", deliveries, err)
	}
	if _, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(3*time.Minute), 100); err != nil {
		t.Fatalf("merged dispatch err=%v", err)
	}
	waitFakeWebhookCalls(t, fake, 1, 5*time.Second)
	waitServerDeliveriesIdle(t, fx, 5*time.Second)
	// Recovery again does not create or send a second merged event.
	_ = runMergeRecovery(t, fx, time.Now().UTC().Add(4*time.Minute), time.Hour)
	_, _ = fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(5*time.Minute), 100)
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_webhook_deliveries WHERE webhook_id = ? AND event_type = 'pr.merged'`, webhook.ID).Scan(&deliveries); err != nil || deliveries != 1 || fake.count() != 1 {
		t.Fatalf("repeat recovery deliveries=%d calls=%d err=%v", deliveries, fake.count(), err)
	}
}

func TestServerWebhookTestEndpointSuccessFailureTLSAndRedirectPolicy(t *testing.T) {
	fx, _, _, admin, _, _, _ := newServerWebhookFixture(t)
	ctx := context.Background()
	webhook := createServerTestWebhook(t, fx, admin, []string{"issue.opened"}, "test-endpoint-secret")

	fake := &fakeWebhookTransport{}
	fx.service.SetNotificationWebhookTransport(fake)
	result, err := fx.service.TestAdminWebhook(ctx, admin, webhook.ID, apiMeta())
	if err != nil || !result.OK || result.Error != nil || fake.count() != 1 {
		t.Fatalf("test success result=%+v err=%v calls=%d", result, err, fake.count())
	}
	request := fake.last()
	if request.Headers["X-Parametron-Event"] != "test" || request.URL != webhook.URL {
		t.Fatalf("test request = %+v", request)
	}
	var payload map[string]any
	_ = json.Unmarshal(request.Body, &payload)
	if payload["event_type"] != "test" {
		t.Fatalf("test payload = %+v", payload)
	}
	detail := latestServerWebhook(t, fx, admin, webhook.ID)
	if detail.LastDelivery == nil || detail.LastDelivery.Status != "delivered" || detail.LastDelivery.Error != nil {
		t.Fatalf("test last delivery = %+v", detail.LastDelivery)
	}

	// Failure is reported as ok=false with safe code/message (secret/url absent).
	failing := &fakeWebhookTransport{failCount: 1, err: errors.New("connect to https://hooks.example.test/server?token=url-token-secret failed")}
	fx.service.SetNotificationWebhookTransport(failing)
	result, err = fx.service.TestAdminWebhook(ctx, admin, webhook.ID, apiMeta())
	if err != nil || result.OK || result.Error == nil || result.Error.Code == "" || result.Error.Message == "" {
		t.Fatalf("test failure result=%+v err=%v", result, err)
	}
	raw, _ := json.Marshal(result)
	if strings.Contains(string(raw), "url-token-secret") || strings.Contains(string(raw), "hooks.example.test") || strings.Contains(string(raw), "test-endpoint-secret") {
		t.Fatalf("test error leaked destination/secret: %s", raw)
	}
	detail = latestServerWebhook(t, fx, admin, webhook.ID)
	if detail.LastDelivery == nil || detail.LastDelivery.Status != "failed" || detail.LastDelivery.Error == nil {
		t.Fatalf("failed last delivery = %+v", detail.LastDelivery)
	}
	if strings.Contains(*detail.LastDelivery.Error, "url-token-secret") || strings.Contains(*detail.LastDelivery.Error, "hooks.example.test") {
		t.Fatalf("last_delivery.error leaked destination/secret: %s", *detail.LastDelivery.Error)
	}
	var failedMetadata string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'server.webhook_failed' ORDER BY id DESC LIMIT 1`).Scan(&failedMetadata); err != nil {
		t.Fatalf("failed audit: %v", err)
	}
	if !strings.Contains(failedMetadata, `"name":"Ops server hook"`) || strings.Contains(failedMetadata, "url-token-secret") || strings.Contains(failedMetadata, "hooks.example.test") {
		t.Fatalf("failed audit metadata = %s", failedMetadata)
	}

	// Wrong certificate via real TLS transport: webhook_tls_failed, no retry.
	allowPrivate := fx.service.ConfigureNotificationDelivery(service.NotificationDeliveryPolicy{
		WebhookAllowPrivateTargets: true, SMTPTimeout: 2 * time.Second,
	})
	if allowPrivate != nil {
		t.Fatal(allowPrivate)
	}
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer tlsServer.Close()
	tlsHook, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
		Name: "TLS hook", URL: tlsServer.URL + "/hook", Events: []string{"issue.opened"}, Secret: "tls-secret-value",
	}, apiMeta())
	if err != nil {
		t.Fatalf("create TLS hook: %v", err)
	}
	fx.service.SetNotificationWebhookTransport(nil)
	result, err = fx.service.TestAdminWebhook(ctx, admin, tlsHook.ID, apiMeta())
	if err != nil || result.OK || result.Error == nil || result.Error.Code != "webhook_tls_failed" {
		t.Fatalf("wrong certificate test = %+v err=%v", result, err)
	}
	if strings.Contains(result.Error.Message, tlsServer.URL) || strings.Contains(result.Error.Message, "tls-secret-value") {
		t.Fatalf("tls error leaked url/secret: %+v", result.Error)
	}

	// Redirect into a metadata/own-network target is re-checked and denied.
	redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	}))
	defer redirectServer.Close()
	allowRedirect := fx.service.ConfigureNotificationDelivery(service.NotificationDeliveryPolicy{
		WebhookAllowHTTP: true, WebhookAllowPrivateTargets: true, WebhookMaxRedirects: 1, SMTPTimeout: 2 * time.Second,
	})
	if allowRedirect != nil {
		t.Fatal(allowRedirect)
	}
	redirectHook, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
		Name: "Redirect hook", URL: redirectServer.URL + "/redirect", Events: []string{"issue.opened"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("create redirect hook: %v", err)
	}
	result, err = fx.service.TestAdminWebhook(ctx, admin, redirectHook.ID, apiMeta())
	if err != nil || result.OK || result.Error == nil || result.Error.Code != "webhook_target_denied" {
		t.Fatalf("redirect policy test = %+v err=%v", result, err)
	}
	if strings.Contains(result.Error.Message, redirectServer.URL) {
		t.Fatalf("redirect error leaked url: %+v", result.Error)
	}
}

func TestServerWebhooksSurviveBackupAndRestore(t *testing.T) {
	fx, _, _, admin, _, _, _ := newServerWebhookFixture(t)
	ctx := context.Background()
	webhook := createServerTestWebhook(t, fx, admin, []string{"issue.opened", "pr.merged"}, "backup-webhook-secret")
	dataDir := filepath.Dir(fx.gitRoot)
	backupDir := filepath.Join(t.TempDir(), "parametron-backup-server-webhooks")
	if _, err := backup.Create(ctx, backup.CreateOptions{DataDir: dataDir, BackupDir: backupDir, Objects: fx.objects}); err != nil {
		t.Fatalf("backup.Create: %v", err)
	}
	restoreDir := filepath.Join(t.TempDir(), "restored")
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: restoreDir}); err != nil {
		t.Fatalf("backup.Restore: %v", err)
	}
	restoredDB, err := storage.Open(filepath.Join(restoreDir, "pdm.db"))
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer restoredDB.Close()
	restoredStore := store.New(restoredDB)
	restoredAdmin, err := restoredStore.GetUserByUsername(ctx, admin.Username)
	if err != nil {
		t.Fatalf("restored admin: %v", err)
	}
	restoredKeyring, err := keyring.LoadExisting(filepath.Join(restoreDir, "notification.key"))
	if err != nil {
		t.Fatalf("restored notification key: %v", err)
	}
	restoredObjects := objstore.NewLocal(filepath.Join(restoreDir, "objects"))
	restored := service.NewWithObjectURLSignerAndNotificationKeyring(restoredStore, filepath.Join(restoreDir, "git"), restoredObjects, fx.presigner, nil, restoredKeyring)
	list, err := restored.ListAdminWebhooks(ctx, restoredAdmin)
	if err != nil || len(list.Webhooks) != 1 {
		t.Fatalf("restored admin webhooks = %+v err=%v", list, err)
	}
	restoredHook := list.Webhooks[0]
	if restoredHook.ID != webhook.ID || restoredHook.Name != webhook.Name || restoredHook.URL != webhook.URL ||
		!restoredHook.HasSecret || len(restoredHook.Events) != 2 {
		t.Fatalf("restored hook = %+v", restoredHook)
	}
	var encryptedURL, encryptedSecret string
	if err := restoredDB.QueryRowContext(ctx, `SELECT url_encrypted, secret_encrypted FROM server_webhooks WHERE id = ?`, webhook.ID).
		Scan(&encryptedURL, &encryptedSecret); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(encryptedURL, "hooks.example.test") || strings.Contains(encryptedSecret, "backup-webhook-secret") {
		t.Fatal("restored webhook stored plaintext URL/secret")
	}
	fake := &fakeWebhookTransport{}
	restored.SetNotificationWebhookTransport(fake)
	result, err := restored.TestAdminWebhook(ctx, restoredAdmin, restoredHook.ID, apiMeta())
	if err != nil || !result.OK || fake.count() != 1 {
		t.Fatalf("restored test webhook = %+v err=%v calls=%d", result, err, fake.count())
	}
	mac := hmac.New(sha256.New, []byte("backup-webhook-secret"))
	request := fake.last()
	_, _ = mac.Write([]byte(request.Headers["X-Parametron-Timestamp"] + "." + string(request.Body)))
	if request.Headers["X-Parametron-Signature"] != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("restored signature mismatch headers=%+v", request.Headers)
	}
	_ = os.Remove(backupDir)
}

func (f *fakeWebhookTransport) requestAt(index int) service.WebhookDeliveryRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[index]
}

func TestServerWebhookDeliveryRepeatsAndDeadAddress(t *testing.T) {
	fx, owner, _, admin, _, repo, _ := newServerWebhookFixture(t)
	ctx := context.Background()
	webhook := createServerTestWebhook(t, fx, admin, []string{"issue.opened"}, "repeat-secret")
	fake := &fakeWebhookTransport{failCount: 1, status: 500, err: errors.New("temporary transport failure")}
	fx.service.SetNotificationWebhookTransport(fake)
	if _, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "repeat issue"}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().UTC().Add(time.Minute)
	result, err := fx.service.DispatchNotifications(ctx, t0, 100)
	if err != nil || result.Deliveries != 1 {
		t.Fatalf("first failed dispatch=%+v err=%v", result, err)
	}
	waitFakeWebhookCalls(t, fake, 1, 5*time.Second)
	waitForCondition(t, 5*time.Second, "waiting after retryable failure", func() bool {
		detail := latestServerWebhook(t, fx, admin, webhook.ID)
		return detail.LastDelivery != nil && detail.LastDelivery.Status == "waiting" && detail.LastDelivery.Error != nil
	})
	result, err = fx.service.DispatchNotifications(ctx, t0.Add(31*time.Second), 100)
	if err != nil || result.Deliveries != 1 {
		t.Fatalf("second successful dispatch=%+v err=%v", result, err)
	}
	waitFakeWebhookCalls(t, fake, 2, 5*time.Second)
	waitForCondition(t, 5*time.Second, "delivered after retry", func() bool {
		detail := latestServerWebhook(t, fx, admin, webhook.ID)
		return detail.LastDelivery != nil && detail.LastDelivery.Status == "delivered" && detail.LastDelivery.Error == nil
	})

	// Dead address with the default transport returns a safe connection error.
	if err := fx.service.ConfigureNotificationDelivery(service.NotificationDeliveryPolicy{
		WebhookAllowHTTP: true, WebhookAllowPrivateTargets: true, SMTPTimeout: 2 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := listener.Addr().String()
	_ = listener.Close()
	deadHook, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
		Name: "Dead hook", URL: "http://" + deadAddr + "/dead", Events: []string{"issue.opened"}, Secret: "dead-secret",
	}, apiMeta())
	if err != nil {
		t.Fatalf("create dead hook: %v", err)
	}
	fx.service.SetNotificationWebhookTransport(nil)
	testResult, err := fx.service.TestAdminWebhook(ctx, admin, deadHook.ID, apiMeta())
	if err != nil || testResult.OK || testResult.Error == nil || testResult.Error.Code != "webhook_connection_failed" {
		t.Fatalf("dead address test = %+v err=%v", testResult, err)
	}
	if strings.Contains(testResult.Error.Message, deadAddr) || strings.Contains(testResult.Error.Message, "dead-secret") {
		t.Fatalf("dead address error leaked destination/secret: %+v", testResult.Error)
	}
}

type routingWebhookTransport struct {
	mu       sync.Mutex
	handlers map[string]func(context.Context, service.WebhookDeliveryRequest) (int, error)
	requests map[string][]service.WebhookDeliveryRequest
}

func newRoutingWebhookTransport() *routingWebhookTransport {
	return &routingWebhookTransport{
		handlers: map[string]func(context.Context, service.WebhookDeliveryRequest) (int, error){},
		requests: map[string][]service.WebhookDeliveryRequest{},
	}
}

func (t *routingWebhookTransport) Deliver(ctx context.Context, request service.WebhookDeliveryRequest) (int, error) {
	t.mu.Lock()
	copied := request
	copied.Body = append([]byte(nil), request.Body...)
	copied.Headers = map[string]string{}
	for key, value := range request.Headers {
		copied.Headers[key] = value
	}
	t.requests[request.URL] = append(t.requests[request.URL], copied)
	handler := t.handlers[request.URL]
	t.mu.Unlock()
	if handler != nil {
		return handler(ctx, request)
	}
	return 204, nil
}

func (t *routingWebhookTransport) count(url string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.requests[url])
}

func (t *routingWebhookTransport) payloads(url string) []service.WebhookDeliveryRequest {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]service.WebhookDeliveryRequest(nil), t.requests[url]...)
}

func TestServerWebhookSlowEndpointDoesNotDelayOtherWebhookOrInApp(t *testing.T) {
	fx, owner, carol, admin, project, repo, _ := newServerWebhookFixture(t)
	ctx := context.Background()
	ruleConfig := []byte(`apiVersion: parametron.pdm/v1
kind: NotificationRules
debounce_seconds: 0
rules:
  - name: issue-open-notify
    events:
      - issue.opened
    recipients:
      - user: carol
`)
	_ = updateConfigFile(t, fx, owner, project.ConfigRepoID, "notifications/rules.yaml", ruleConfig, "server-webhook-inapp-rule")
	_, _ = fx.db.ExecContext(ctx, `DELETE FROM notifications`)
	_, _ = fx.db.ExecContext(ctx, `DELETE FROM notification_outbox`)
	urlA := "https://hooks.example.test/fast"
	urlB := "https://hooks.example.test/hanging"
	_, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{Name: "Fast A", URL: urlA, Events: []string{"issue.opened"}}, apiMeta())
	if err != nil {
		t.Fatal(err)
	}
	_, err = fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{Name: "Hanging B", URL: urlB, Events: []string{"issue.opened"}}, apiMeta())
	if err != nil {
		t.Fatal(err)
	}
	releaseB := make(chan struct{})
	transport := newRoutingWebhookTransport()
	transport.handlers[urlB] = func(callCtx context.Context, _ service.WebhookDeliveryRequest) (int, error) {
		select {
		case <-callCtx.Done():
			return 0, callCtx.Err()
		case <-releaseB:
			return 204, nil
		}
	}
	fx.service.SetNotificationWebhookTransport(transport)
	const issueCount = 105
	for i := 0; i < issueCount; i++ {
		if _, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
			IssueType: "defect", Title: fmt.Sprintf("burst issue %d", i),
		}, apiMeta()); err != nil {
			t.Fatalf("burst issue %d: %v", i, err)
		}
	}
	t0 := time.Now().UTC().Add(time.Minute)
	start := time.Now()
	result, err := fx.service.DispatchNotifications(ctx, t0, 500)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DispatchNotifications: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("dispatch pass waited for hanging webhook: %v (result=%+v)", elapsed, result)
	}
	waitForCondition(t, 5*time.Second, "fast webhook drained burst", func() bool { return transport.count(urlA) >= issueCount })
	if hanging := transport.count(urlB); hanging != 4 {
		t.Fatalf("hanging webhook started %d sends, want per-webhook limit 4", hanging)
	}
	var notifications int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications WHERE recipient_user_id = ?`, carol.ID).Scan(&notifications); err != nil || notifications == 0 {
		t.Fatalf("in-app notifications during hang = %d err=%v", notifications, err)
	}
	// A new message for the fast webhook must not wait behind B's backlog.
	newIssue, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "new while B hangs",
	}, apiMeta())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.service.DispatchNotifications(ctx, t0.Add(time.Minute), 500); err != nil {
		t.Fatalf("second DispatchNotifications: %v", err)
	}
	waitForCondition(t, 4*time.Second, "fast webhook gets new message", func() bool {
		for _, req := range transport.payloads(urlA) {
			var payload map[string]any
			if json.Unmarshal(req.Body, &payload) == nil && payload["work_item_number"] == float64(newIssue.Number) {
				return true
			}
		}
		return false
	})
	if transport.count(urlB) != 4 {
		t.Fatalf("new B message bypassed hanging limit: started=%d", transport.count(urlB))
	}
	waitForCondition(t, 4*time.Second, "new in-app notification", func() bool {
		var count int
		if err := fx.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM notifications WHERE target_id = ? AND event_type = 'issue.opened' AND recipient_user_id = ?`, strconv.Itoa(newIssue.Number), carol.ID,
		).Scan(&count); err != nil {
			return false
		}
		return count > 0
	})
	close(releaseB)
	waitForCondition(t, 5*time.Second, "hanging webhook drains after release", func() bool {
		return transport.count(urlB) >= issueCount+1
	})
	waitServerDeliveriesIdle(t, fx, 5*time.Second)
}

func TestServerWebhookOffOnWhileWaitingForFreePlaceSendsNoOldMessages(t *testing.T) {
	fx, owner, _, admin, _, repo, _ := newServerWebhookFixture(t)
	ctx := context.Background()
	urlB := "https://hooks.example.test/off-on-b"
	hook, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
		Name: "Off On B", URL: urlB, Events: []string{"issue.opened"},
	}, apiMeta())
	if err != nil {
		t.Fatal(err)
	}
	releaseB := make(chan struct{})
	transport := newRoutingWebhookTransport()
	transport.handlers[urlB] = func(callCtx context.Context, _ service.WebhookDeliveryRequest) (int, error) {
		select {
		case <-callCtx.Done():
			return 0, callCtx.Err()
		case <-releaseB:
			return 204, nil
		}
	}
	fx.service.SetNotificationWebhookTransport(transport)
	for i := 0; i < 40; i++ {
		if _, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
			IssueType: "defect", Title: fmt.Sprintf("off-on issue %d", i),
		}, apiMeta()); err != nil {
			t.Fatalf("issue %d: %v", i, err)
		}
	}
	if _, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(time.Minute), 500); err != nil {
		t.Fatalf("DispatchNotifications: %v", err)
	}
	waitForCondition(t, 4*time.Second, "hanging webhook fills its limit", func() bool { return transport.count(urlB) == 4 })
	disabled := false
	if _, err := fx.service.UpdateAdminWebhook(ctx, admin, hook.ID, service.UpdateAdminWebhookInput{Enabled: &disabled}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	enabled := true
	if _, err := fx.service.UpdateAdminWebhook(ctx, admin, hook.ID, service.UpdateAdminWebhookInput{Enabled: &enabled}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	close(releaseB)
	// The 4 sends already in flight may finish, but none of the 36 queued old
	// messages may be sent after the off/on cycle.
	time.Sleep(300 * time.Millisecond)
	if counts := transport.count(urlB); counts != 4 {
		t.Fatalf("old queued messages were sent after off/on: calls=%d want 4", counts)
	}
	var pending int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_webhook_deliveries WHERE webhook_id = ? AND status = 'pending'`, hook.ID).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending after off/on=%d err=%v", pending, err)
	}
}

func TestServerWebhookTestInterruptedIsMarkedFailedAtStart(t *testing.T) {
	fx, _, _, admin, _, _, keyPath := newServerWebhookFixture(t)
	ctx := context.Background()
	hook := createServerTestWebhook(t, fx, admin, []string{"issue.opened"}, "interrupt-test-secret")
	started := make(chan struct{})
	release := make(chan struct{})
	transport := newRoutingWebhookTransport()
	transport.handlers[hook.URL] = func(callCtx context.Context, _ service.WebhookDeliveryRequest) (int, error) {
		close(started)
		select {
		case <-callCtx.Done():
			return 0, callCtx.Err()
		case <-release:
			return 204, nil
		}
	}
	fx.service.SetNotificationWebhookTransport(transport)
	reqCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, testErr := fx.service.TestAdminWebhook(reqCtx, admin, hook.ID, apiMeta())
		done <- testErr
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("test request did not reach transport")
	}
	detail := latestServerWebhook(t, fx, admin, hook.ID)
	if detail.LastDelivery == nil || detail.LastDelivery.Status != "waiting" || detail.LastDelivery.Error != nil {
		t.Fatalf("in-flight test last_delivery = %+v, want waiting/pending", detail.LastDelivery)
	}
	var status string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT status FROM server_webhook_deliveries WHERE webhook_id = ? AND event_type = 'test' ORDER BY id DESC LIMIT 1`, hook.ID,
	).Scan(&status); err != nil || status != "pending" {
		t.Fatalf("stored test delivery status=%q err=%v, want pending", status, err)
	}
	kr, err := keyring.LoadExisting(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	restarted := service.NewWithObjectURLSignerAndNotificationKeyring(fx.store, fx.gitRoot, fx.objects, fx.presigner, nil, kr)
	restartedDetail := latestServerWebhook(t, fixture{service: restarted, store: fx.store, db: fx.db}, admin, hook.ID)
	if restartedDetail.LastDelivery == nil || restartedDetail.LastDelivery.Status != "failed" ||
		restartedDetail.LastDelivery.Error == nil || *restartedDetail.LastDelivery.Error != "interrupted" {
		t.Fatalf("restarted last_delivery = %+v, want failed interrupted", restartedDetail.LastDelivery)
	}
	cancel()
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("test request did not finish after cancel")
	}
}

func TestServerWebhookQueuedMessagesUseFreshSendAndAfterAnswerTimes(t *testing.T) {
	fx, owner, _, admin, _, repo, _ := newServerWebhookFixture(t)
	ctx := context.Background()
	url := "https://hooks.example.test/timing"
	if _, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
		Name: "Timing hook", URL: url, Events: []string{"issue.opened"},
	}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	// Five messages fill the 4 per-webhook slots; the fifth waits in the queue.
	for i := 0; i < 5; i++ {
		if _, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
			IssueType: "defect", Title: fmt.Sprintf("timing issue %d", i),
		}, apiMeta()); err != nil {
			t.Fatalf("issue %d: %v", i, err)
		}
	}
	release := make(chan struct{})
	var releaseUnix int64
	transport := newRoutingWebhookTransport()
	started := 0
	transport.handlers[url] = func(callCtx context.Context, request service.WebhookDeliveryRequest) (int, error) {
		transport.mu.Lock()
		started++
		call := started
		transport.mu.Unlock()
		if call <= 4 {
			select {
			case <-callCtx.Done():
				return 0, callCtx.Err()
			case <-release:
			}
		}
		return 0, errors.New("temporary failure")
	}
	fx.service.SetNotificationWebhookTransport(transport)
	if _, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(time.Minute), 100); err != nil {
		t.Fatalf("DispatchNotifications: %v", err)
	}
	waitForCondition(t, 3*time.Second, "first four hanging sends", func() bool {
		transport.mu.Lock()
		defer transport.mu.Unlock()
		return started == 4
	})
	firstRequests := transport.payloads(url)
	if len(firstRequests) < 4 {
		t.Fatalf("first requests=%d want 4", len(firstRequests))
	}
	firstTimestamp, _ := strconv.ParseInt(firstRequests[0].Headers["X-Parametron-Timestamp"], 10, 64)
	time.Sleep(1200 * time.Millisecond)
	releaseUnix = time.Now().UTC().Unix()
	close(release)
	waitForCondition(t, 5*time.Second, "fifth queued send after release", func() bool { return transport.count(url) == 5 })
	waitForCondition(t, 5*time.Second, "all first attempts recorded", func() bool {
		var attempts int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_webhook_deliveries WHERE attempt_count = 1`).Scan(&attempts); err != nil {
			return false
		}
		return attempts == 5
	})
	requests := transport.payloads(url)
	fifthTimestamp, _ := strconv.ParseInt(requests[4].Headers["X-Parametron-Timestamp"], 10, 64)
	if fifthTimestamp <= firstTimestamp || fifthTimestamp < releaseUnix-1 {
		t.Fatalf("queued send timestamp=%d first=%d release=%d, want fresh send time", fifthTimestamp, firstTimestamp, releaseUnix)
	}
	rows, err := fx.db.QueryContext(ctx, `SELECT updated_at, next_attempt_at FROM server_webhook_deliveries ORDER BY id ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var updatedAt, nextAttemptAt string
		if err := rows.Scan(&updatedAt, &nextAttemptAt); err != nil {
			t.Fatal(err)
		}
		updated, err1 := time.Parse(time.RFC3339Nano, updatedAt)
		next, err2 := time.Parse(time.RFC3339Nano, nextAttemptAt)
		if err1 != nil || err2 != nil {
			t.Fatalf("parse timestamps updated=%q next=%q", updatedAt, nextAttemptAt)
		}
		if next.Sub(updated) < 29*time.Second {
			t.Fatalf("next_attempt_at %v is not 30s after failed completion %v", next, updated)
		}
		if updated.Unix() < releaseUnix-1 {
			t.Fatalf("failed completion updated_at %v predates slow answer release %d", updated, releaseUnix)
		}
	}
}

func TestServerWebhookAndInAppDoNotWaitForHangingProjectWebhook(t *testing.T) {
	fx, owner, carol, admin, project, repo, _ := newServerWebhookFixture(t)
	ctx := context.Background()
	ruleConfig := []byte(`apiVersion: parametron.pdm/v1
kind: NotificationRules
debounce_seconds: 0
rules:
  - name: issue-open-notify
    events:
      - issue.opened
    recipients:
      - user: carol
`)
	_ = updateConfigFile(t, fx, owner, project.ConfigRepoID, "notifications/rules.yaml", ruleConfig, "server-webhook-project-hang-rule")
	_, _ = fx.db.ExecContext(ctx, `DELETE FROM notifications`)
	_, _ = fx.db.ExecContext(ctx, `DELETE FROM notification_outbox`)
	projectURL := "https://hooks.example.test/project-hanging"
	serverURL := "https://hooks.example.test/server-fast"
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, project.Slug, service.CreateWebhookEndpointInput{
		Slug: "hanging-project-hook", TargetType: "webhook",
		Config: map[string]any{"url": projectURL},
	}, apiMeta()); err != nil {
		t.Fatalf("create project webhook: %v", err)
	}
	if _, err := fx.service.CreateAdminWebhook(ctx, admin, service.CreateAdminWebhookInput{
		Name: "Fast server", URL: serverURL, Events: []string{"issue.opened"},
	}, apiMeta()); err != nil {
		t.Fatalf("create server webhook: %v", err)
	}
	releaseProject := make(chan struct{})
	projectStarted := make(chan struct{}, 1)
	transport := newRoutingWebhookTransport()
	transport.handlers[projectURL] = func(callCtx context.Context, _ service.WebhookDeliveryRequest) (int, error) {
		select {
		case projectStarted <- struct{}{}:
		default:
		}
		select {
		case <-callCtx.Done():
			return 0, callCtx.Err()
		case <-releaseProject:
			return 204, nil
		}
	}
	fx.service.SetNotificationWebhookTransport(transport)
	for i := 0; i < 3; i++ {
		if _, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
			IssueType: "defect", Title: fmt.Sprintf("project-hang seed %d", i),
		}, apiMeta()); err != nil {
			t.Fatalf("seed issue %d: %v", i, err)
		}
	}
	start := time.Now()
	if _, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(time.Minute), 100); err != nil {
		t.Fatalf("first DispatchNotifications: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("pass waited for hanging project webhook: %v", elapsed)
	}
	select {
	case <-projectStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("hanging project webhook did not start")
	}
	// A new issue while the project run is stuck must reach the server webhook and
	// in-app notification within a few seconds; the project run is skipped.
	newIssue, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "new while project hangs",
	}, apiMeta())
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if _, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(2*time.Minute), 100); err != nil {
		t.Fatalf("second DispatchNotifications: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("second pass waited for hanging project webhook: %v", elapsed)
	}
	waitForCondition(t, 4*time.Second, "server webhook gets new issue while project hangs", func() bool {
		for _, req := range transport.payloads(serverURL) {
			var payload map[string]any
			if json.Unmarshal(req.Body, &payload) == nil && payload["work_item_number"] == float64(newIssue.Number) {
				return true
			}
		}
		return false
	})
	waitForCondition(t, 4*time.Second, "in-app notification while project hangs", func() bool {
		var count int
		if err := fx.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM notifications WHERE recipient_user_id = ? AND target_id = ? AND event_type = 'issue.opened'`,
			carol.ID, strconv.Itoa(newIssue.Number),
		).Scan(&count); err != nil {
			return false
		}
		return count > 0
	})
	close(releaseProject)
	waitForCondition(t, 5*time.Second, "project webhook run drains", func() bool { return transport.count(projectURL) >= 3 })
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish after release")
	}
	waitServerDeliveriesIdle(t, fx, 5*time.Second)
}
