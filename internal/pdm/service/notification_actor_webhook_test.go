package service_test

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

type actorWebhookFixture struct {
	fx      fixture
	owner   model.User
	alice   model.User
	bob     model.User
	carol   model.User
	dave    model.User
	project model.Project
	repo    model.Repository
	webhook *fakeWebhookTransport
	email   *fakeEmailTransport
}

func newActorWebhookFixture(t *testing.T) *actorWebhookFixture {
	t.Helper()
	fx, owner, alice, bob, carol, dave, project, repo := externalEndpointFixture(t)
	ctx := context.Background()
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "actor-hook", TargetType: "webhook", Secret: "actor-hook-secret",
		Config: map[string]any{"url": "https://hooks.example.test/actor"},
	}, apiMeta()); err != nil {
		t.Fatalf("create webhook endpoint: %v", err)
	}
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "actor-mail", TargetType: "email", Secret: "actor-mail-secret",
		Config: map[string]any{"host": "smtp.example.test", "from": "pdm@example.test"},
	}, apiMeta()); err != nil {
		t.Fatalf("create email endpoint: %v", err)
	}
	webhook := &fakeWebhookTransport{}
	email := &fakeEmailTransport{}
	fx.service.SetNotificationWebhookTransport(webhook)
	fx.service.SetNotificationEmailTransport(email)
	return &actorWebhookFixture{
		fx: fx, owner: owner, alice: alice, bob: bob, carol: carol, dave: dave,
		project: project, repo: repo, webhook: webhook, email: email,
	}
}

func actorWebhookRules(recipients string) []byte {
	return []byte("apiVersion: parametron.pdm/v1\nkind: NotificationRules\ndebounce_seconds: 0\nrules:\n  - name: actor-rule\n    events:\n      - issue.opened\n    recipients:\n" + recipients)
}

func (f *actorWebhookFixture) configureRules(t *testing.T, recipients, key string) {
	t.Helper()
	updateConfigFile(t, f.fx, f.owner, f.project.ConfigRepoID, "notifications/rules.yaml", actorWebhookRules(recipients), key)
	clearNotificationTables(t, f.fx)
}

func (f *actorWebhookFixture) dispatchIssueOpened(t *testing.T, actor model.User) service.DispatchNotificationsResult {
	t.Helper()
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	if err := f.fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: f.project.ID, RepoID: f.repo.ID, ActorID: actor.ID,
		EventType: "issue.opened", TargetType: "work_item", TargetID: "1", WorkItemNumber: 1,
		Summary: "actor webhook row", Diff: map[string]any{"state": "open"},
	}, t0); err != nil {
		t.Fatalf("enqueue issue.opened: %v", err)
	}
	result, err := f.fx.service.DispatchNotifications(ctx, t0.Add(time.Second), 100)
	if err != nil {
		t.Fatalf("DispatchNotifications: %v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(f.fx.service, 5*time.Second) {
		t.Fatalf("project delivery run did not finish")
	}
	return result
}

func (f *actorWebhookFixture) inAppRecipients(t *testing.T) []string {
	t.Helper()
	rows, err := f.fx.db.QueryContext(context.Background(),
		`SELECT u.username FROM notifications n JOIN users u ON u.id = n.recipient_user_id WHERE n.project_id = ? ORDER BY u.username`, f.project.ID)
	if err != nil {
		t.Fatalf("query in-app recipients: %v", err)
	}
	defer rows.Close()
	names := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan in-app recipient: %v", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate in-app recipients: %v", err)
	}
	return names
}

func (f *actorWebhookFixture) emailRecipients() []string {
	messages := f.email.deliveredMessages()
	addresses := make([]string, 0, len(messages))
	for _, message := range messages {
		addresses = append(addresses, message.To)
	}
	sort.Strings(addresses)
	return addresses
}

func TestWebhookRecipientRuleTable(t *testing.T) {
	cases := []struct {
		name             string
		recipients       string
		actor            func(*actorWebhookFixture) model.User
		prepare          func(*testing.T, *actorWebhookFixture)
		wantInApp        []string
		wantEmails       []string
		wantWebhook      bool
		wantWebhookUsers []string
	}{
		{
			name:             "only actor who may see it",
			recipients:       "      - user: alice\n",
			actor:            func(f *actorWebhookFixture) model.User { return f.alice },
			wantWebhook:      true,
			wantWebhookUsers: []string{},
		},
		{
			name:             "actor and others who may see it",
			recipients:       "      - user: alice\n      - user: carol\n",
			actor:            func(f *actorWebhookFixture) model.User { return f.alice },
			wantInApp:        []string{"carol"},
			wantEmails:       []string{"carol@example.test"},
			wantWebhook:      true,
			wantWebhookUsers: []string{"carol"},
		},
		{
			name:             "actor may see it and others may not",
			recipients:       "      - user: alice\n      - user: dave\n",
			actor:            func(f *actorWebhookFixture) model.User { return f.alice },
			wantWebhook:      true,
			wantWebhookUsers: []string{},
		},
		{
			name:             "only others who may see it",
			recipients:       "      - user: alice\n",
			actor:            func(f *actorWebhookFixture) model.User { return f.owner },
			wantInApp:        []string{"alice"},
			wantEmails:       []string{"alice@example.test"},
			wantWebhook:      true,
			wantWebhookUsers: []string{"alice"},
		},
		{
			name:       "nobody who may see it actor included",
			recipients: "      - user: alice\n",
			actor:      func(f *actorWebhookFixture) model.User { return f.alice },
			prepare: func(t *testing.T, f *actorWebhookFixture) {
				assignTeamMembers(t, f.fx, f.owner, "notify", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{}})
			},
		},
		{
			name:       "no user at all empty team",
			recipients: "      - team: mechanical\n",
			actor:      func(f *actorWebhookFixture) model.User { return f.owner },
			prepare: func(t *testing.T, f *actorWebhookFixture) {
				assignTeamMembers(t, f.fx, f.owner, "notify", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{}})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newActorWebhookFixture(t)
			f.configureRules(t, tc.recipients, "actor-webhook-"+strings.ReplaceAll(tc.name, " ", "-"))
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			actor := tc.actor(f)
			if actor.Email == "" {
				t.Fatalf("actor %s must have an email address for the table test", actor.Username)
			}
			result := f.dispatchIssueOpened(t, actor)

			inApp := f.inAppRecipients(t)
			wantInApp := append([]string{}, tc.wantInApp...)
			sort.Strings(wantInApp)
			if strings.Join(inApp, ",") != strings.Join(wantInApp, ",") {
				t.Fatalf("in-app recipients = %v, want %v", inApp, wantInApp)
			}
			emails := f.emailRecipients()
			wantEmails := append([]string{}, tc.wantEmails...)
			sort.Strings(wantEmails)
			if strings.Join(emails, ",") != strings.Join(wantEmails, ",") {
				t.Fatalf("email recipients = %v, want %v", emails, wantEmails)
			}
			wantDeliveries := len(wantEmails)
			if tc.wantWebhook {
				wantDeliveries++
			}
			_ = wantDeliveries
			if result.Notifications != len(wantInApp) {
				t.Fatalf("dispatch result = %+v, want notifications=%d", result, len(wantInApp))
			}
			if !tc.wantWebhook {
				if f.webhook.count() != 0 {
					t.Fatalf("webhook calls = %d, want 0", f.webhook.count())
				}
				return
			}
			if f.webhook.count() != 1 {
				t.Fatalf("webhook calls = %d, want 1", f.webhook.count())
			}
			raw := f.webhook.last().Body
			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("decode webhook body: %v", err)
			}
			recipients, ok := payload["recipients"].([]any)
			if !ok {
				t.Fatalf("webhook recipients is not a JSON list: %s", raw)
			}
			gotUsers := make([]string, 0, len(recipients))
			for _, entry := range recipients {
				name, ok := entry.(string)
				if !ok {
					t.Fatalf("webhook recipient entry is not a string: %s", raw)
				}
				gotUsers = append(gotUsers, name)
			}
			wantUsers := append([]string{}, tc.wantWebhookUsers...)
			sort.Strings(gotUsers)
			sort.Strings(wantUsers)
			if strings.Join(gotUsers, ",") != strings.Join(wantUsers, ",") {
				t.Fatalf("webhook recipients = %v, want %v body=%s", gotUsers, wantUsers, raw)
			}
			if payload["actor_username"] != actor.Username {
				t.Fatalf("webhook actor_username = %v, want %q", payload["actor_username"], actor.Username)
			}
			if len(wantUsers) == 0 && !strings.Contains(string(raw), `"recipients":[]`) {
				t.Fatalf("empty webhook recipients must be [] in raw body: %s", raw)
			}
		})
	}
}

func TestWebhookActorLosesAccessBeforeDispatch(t *testing.T) {
	f := newActorWebhookFixture(t)
	f.configureRules(t, "      - user: alice\n", "actor-lost-access")
	// Alice is explicitly listed as recipient but loses repository access
	// before dispatch (removed from mechanical on a private project).
	assignTeamMembers(t, f.fx, f.owner, "notify", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{}})
	result := f.dispatchIssueOpened(t, f.alice)
	if result.Notifications != 0 || f.webhook.count() != 0 || f.email.attemptCount() != 0 {
		t.Fatalf("actor lost access dispatch = %+v webhook=%d email=%d", result, f.webhook.count(), f.email.attemptCount())
	}
}

func TestWebhookHiddenRepositoryActorRecipientNeverSends(t *testing.T) {
	f := newActorWebhookFixture(t)
	f.configureRules(t, "      - team: product-team\n", "actor-hidden-repo")
	// in-revision hides product-team; actor bob is in product-team, so the
	// actor's own access check must keep the hidden repository from reaching
	// the webhook.
	setRepoStatus(t, f.fx, f.repo.ID, f.owner.ID, "in-revision")
	result := f.dispatchIssueOpened(t, f.bob)
	if result.Notifications != 0 || f.webhook.count() != 0 || f.email.attemptCount() != 0 {
		t.Fatalf("hidden repo actor-recipient dispatch = %+v webhook=%d email=%d", result, f.webhook.count(), f.email.attemptCount())
	}
}

func TestSingleUserProjectPullRequestSendsWebhookWithoutInAppNotification(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "solo")
	project := ownedProject(t, fx, owner, "solo", "private")
	repo, err := fx.service.CreateRepository(ctx, owner, "solo", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "solo", service.CreateWebhookEndpointInput{
		Slug: "solo-hook", TargetType: "webhook", Secret: "solo-hook-secret",
		Config: map[string]any{"url": "https://hooks.example.test/solo"},
	}, apiMeta()); err != nil {
		t.Fatalf("create solo webhook: %v", err)
	}
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "solo", service.CreateWebhookEndpointInput{
		Slug: "solo-mail", TargetType: "email", Secret: "solo-mail-secret",
		Config: map[string]any{"host": "smtp.example.test", "from": "pdm@example.test"},
	}, apiMeta()); err != nil {
		t.Fatalf("create solo email: %v", err)
	}
	webhook := &fakeWebhookTransport{}
	email := &fakeEmailTransport{}
	fx.service.SetNotificationWebhookTransport(webhook)
	fx.service.SetNotificationEmailTransport(email)
	clearNotificationTables(t, fx)

	_ = seedRepoFiles(t, fx, repo.ID, "solo-main", map[string][]byte{"docs/a.txt": []byte("a\n")})
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "solo-feature", "docs/b.txt", []byte("b\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Solo PR", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	result, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(2*time.Minute), 100)
	if err != nil {
		t.Fatalf("DispatchNotifications: %v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatalf("project delivery run did not finish")
	}
	if result.Notifications != 0 || webhook.count() != 1 || email.attemptCount() != 0 {
		t.Fatalf("solo PR dispatch = %+v webhook=%d email=%d", result, webhook.count(), email.attemptCount())
	}
	notifications, err := fx.service.ListNotifications(ctx, owner, service.NotificationListFilter{Limit: 100})
	if err != nil || len(notifications) != 0 {
		t.Fatalf("solo owner notifications = %+v err=%v, want none", notifications, err)
	}
	var notificationRows int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications WHERE project_id = ?`, project.ID).Scan(&notificationRows); err != nil || notificationRows != 0 {
		t.Fatalf("solo notification rows = %d err=%v, want 0", notificationRows, err)
	}
	raw := webhook.last().Body
	if !strings.Contains(string(raw), `"recipients":[]`) {
		t.Fatalf("solo PR webhook recipients must be []: %s", raw)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("decode solo webhook: %v", err)
	}
	if payload["event_type"] != "pr.opened" || payload["actor_username"] != owner.Username ||
		payload["target_type"] != "work_item" || payload["target_id"] != strconv.Itoa(pr.Number) {
		t.Fatalf("unexpected solo PR webhook payload: %+v", payload)
	}
}
