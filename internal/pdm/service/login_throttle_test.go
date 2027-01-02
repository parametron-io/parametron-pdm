package service

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"parametron/internal/pdm/model"
)

const loginTestPassword = "CorrectPass1!"

func createLoginTestUser(t *testing.T, fx *taskTestFixture, username, email string) model.User {
	t.Helper()
	mustChange := false
	user, err := fx.svc.CreateUser(context.Background(), fx.user, CreateUserInput{
		Username: username, Email: email, Password: loginTestPassword, MustChangePassword: &mustChange,
	}, taskMeta())
	if err != nil {
		t.Fatalf("CreateUser(%s): %v", username, err)
	}
	return user
}

func loginTestAttempt(t *testing.T, fx *taskTestFixture, identifier, password string) error {
	t.Helper()
	_, err := fx.svc.Login(context.Background(), LoginInput{Username: identifier, Password: password}, taskMeta())
	return err
}

func auditActionCount(t *testing.T, fx *taskTestFixture, action string) int {
	t.Helper()
	var count int
	if err := fx.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(&count); err != nil {
		t.Fatalf("count audit %s: %v", action, err)
	}
	return count
}

func assertLoginPause(t *testing.T, err error, wantSeconds int) {
	t.Helper()
	if model.Code(err) != "too_many_sign_ins" {
		t.Fatalf("error code = %q, want too_many_sign_ins (err=%v)", model.Code(err), err)
	}
	domain, ok := err.(*model.Error)
	if !ok {
		t.Fatalf("error type = %T, want *model.Error", err)
	}
	seconds, ok := domain.Details["retry_after_seconds"].(int)
	if !ok || seconds != wantSeconds {
		t.Fatalf("retry_after_seconds = %v, want %d", domain.Details["retry_after_seconds"], wantSeconds)
	}
}

func TestLoginThrottleFifthWaitDoublingMaximumIdleResetAndAudit(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	current := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	fx.svc.authNow = func() time.Time { return current }
	alice := createLoginTestUser(t, fx, "alice", "alice@example.test")

	for i := 0; i < 4; i++ {
		if err := loginTestAttempt(t, fx, "alice", "wrong-password"); model.Code(err) != "invalid_credentials" {
			t.Fatalf("wrong attempt %d code=%q err=%v", i+1, model.Code(err), err)
		}
	}
	if got := auditActionCount(t, fx, "auth.login_paused"); got != 0 {
		t.Fatalf("login_paused after 4 wrong = %d, want 0", got)
	}
	fifth := loginTestAttempt(t, fx, "alice", "wrong-password")
	assertLoginPause(t, fifth, 30)
	if got := auditActionCount(t, fx, "auth.login_paused"); got != 1 {
		t.Fatalf("login_paused after fifth = %d, want 1", got)
	}
	var pausedUsername string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'auth.login_paused' ORDER BY id DESC LIMIT 1`).Scan(&pausedUsername); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pausedUsername, `"username":"alice"`) || !strings.Contains(pausedUsername, `"userId":`+strconv.FormatInt(alice.ID, 10)) {
		t.Fatalf("login_paused metadata = %s, want username alice and userId %d", pausedUsername, alice.ID)
	}
	failedCount := auditActionCount(t, fx, "auth.login_failed")

	// During the wait neither correct nor wrong passwords are checked, the wait
	// does not grow, and blocked attempts add no audit entry.
	current = current.Add(10 * time.Second)
	assertLoginPause(t, loginTestAttempt(t, fx, "alice", loginTestPassword), 20)
	assertLoginPause(t, loginTestAttempt(t, fx, "alice", "wrong-password"), 20)
	if got := auditActionCount(t, fx, "auth.login_paused"); got != 1 {
		t.Fatalf("blocked attempts added login_paused entries: %d", got)
	}
	if got := auditActionCount(t, fx, "auth.login_failed"); got != failedCount {
		t.Fatalf("blocked attempts added audit entries: login_failed %d -> %d", failedCount, got)
	}

	// After the wait a correct password succeeds and resets the counter.
	current = current.Add(20 * time.Second)
	if _, err := fx.svc.Login(ctx, LoginInput{Username: "alice", Password: loginTestPassword}, taskMeta()); err != nil {
		t.Fatalf("correct password after wait: %v", err)
	}
	if count := fx.svc.loginThrottle.entryCount(); count != 0 {
		t.Fatalf("throttle entries after successful login = %d, want 0", count)
	}
	for i := 0; i < 4; i++ {
		if err := loginTestAttempt(t, fx, "alice", "wrong-password"); model.Code(err) != "invalid_credentials" {
			t.Fatalf("after reset wrong %d code=%q", i+1, model.Code(err))
		}
	}
	assertLoginPause(t, loginTestAttempt(t, fx, "alice", "wrong-password"), 30)
	// Blocked attempts during this first wait must not count toward the next wait.
	for _, step := range []struct {
		advance time.Duration
		wait    int
	}{{10 * time.Second, 20}, {10 * time.Second, 10}, {5 * time.Second, 5}} {
		current = current.Add(step.advance)
		assertLoginPause(t, loginTestAttempt(t, fx, "alice", "wrong-password"), step.wait)
	}
	assertLoginPause(t, loginTestAttempt(t, fx, "alice", "wrong-password"), 5)
	if entry, ok := fx.svc.loginThrottle.entryForTest(accountThrottleKey(alice.ID)); !ok || entry.failures != 5 {
		t.Fatalf("blocked wait attempts changed failure count: entry=%+v ok=%v", entry, ok)
	}

	// Each further wrong attempt after the wait expires doubles 30s up to 5m;
	// attempts during the wait above did not add to this next 60s wait.
	current = current.Add(5 * time.Second)
	assertLoginPause(t, loginTestAttempt(t, fx, "alice", "wrong-password"), 60)
	for _, tc := range []struct {
		advance time.Duration
		wait    int
	}{{60 * time.Second, 120}, {120 * time.Second, 240}, {240 * time.Second, 300}, {300 * time.Second, 300}} {
		current = current.Add(tc.advance)
		assertLoginPause(t, loginTestAttempt(t, fx, "alice", "wrong-password"), tc.wait)
	}
	if got := auditActionCount(t, fx, "auth.login_paused"); got != 2+5 {
		t.Fatalf("login_paused entries = %d, want %d", got, 2+5)
	}

	// Four wrong attempts then 15 minutes without an attempt reset to zero.
	current = current.Add(15 * time.Minute)
	for i := 0; i < 4; i++ {
		if err := loginTestAttempt(t, fx, "alice", "wrong-password"); model.Code(err) != "invalid_credentials" {
			t.Fatalf("fresh wrong %d code=%q", i+1, model.Code(err))
		}
	}
	current = current.Add(15 * time.Minute)
	if err := loginTestAttempt(t, fx, "alice", "wrong-password"); model.Code(err) != "invalid_credentials" {
		t.Fatalf("15m idle did not reset counter: code=%q err=%v", model.Code(err), err)
	}
	for i := 0; i < 3; i++ {
		if err := loginTestAttempt(t, fx, "alice", "wrong-password"); model.Code(err) != "invalid_credentials" {
			t.Fatalf("post-idle wrong %d code=%q", i+1, model.Code(err))
		}
	}
	assertLoginPause(t, loginTestAttempt(t, fx, "alice", "wrong-password"), 30)
}

func TestLoginThrottleUsernameEmailUnknownDisabledAndPasswordChange(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	current := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	fx.svc.authNow = func() time.Time { return current }
	createLoginTestUser(t, fx, "dana", "dana@example.test")

	// Username and email share one account counter.
	identifiers := []string{"dana", "dana@example.test", "dana", "dana@example.test"}
	for i, identifier := range identifiers {
		if err := loginTestAttempt(t, fx, identifier, "wrong-password"); model.Code(err) != "invalid_credentials" {
			t.Fatalf("mixed identifier %s attempt %d code=%q", identifier, i+1, model.Code(err))
		}
	}
	assertLoginPause(t, loginTestAttempt(t, fx, "dana@example.test", "wrong-password"), 30)
	current = current.Add(10 * time.Second)
	assertLoginPause(t, loginTestAttempt(t, fx, "dana", loginTestPassword), 20)

	// Unknown names are counted by typed text without upper/lower case.
	current = current.Add(time.Hour)
	for i, identifier := range []string{"Ghost", "ghost", "GHOST", "ghost"} {
		if err := loginTestAttempt(t, fx, identifier, "wrong-password"); model.Code(err) != "invalid_credentials" {
			t.Fatalf("unknown %s attempt %d code=%q", identifier, i+1, model.Code(err))
		}
	}
	assertLoginPause(t, loginTestAttempt(t, fx, "Ghost", "wrong-password"), 30)

	// A deactivated name gives the same answers (including for the right password).
	current = current.Add(time.Hour)
	disabled := createLoginTestUser(t, fx, "deactivated", "deactivated@example.test")
	if _, err := fx.svc.SetUserDisabled(ctx, fx.user, disabled.ID, true, taskMeta()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := loginTestAttempt(t, fx, "deactivated", loginTestPassword); model.Code(err) != "invalid_credentials" {
			t.Fatalf("disabled attempt %d code=%q", i+1, model.Code(err))
		}
	}
	assertLoginPause(t, loginTestAttempt(t, fx, "deactivated", loginTestPassword), 30)

	// Wrong current passwords in POST /auth/password share the same counter.
	current = current.Add(time.Hour)
	erin := createLoginTestUser(t, fx, "erin", "erin@example.test")
	for i := 0; i < 3; i++ {
		err := fx.svc.ChangePassword(ctx, erin, ChangePasswordInput{CurrentPassword: "wrong-password", NewPassword: "NewPass123!"}, "", taskMeta())
		if model.Code(err) != "wrong_password" {
			t.Fatalf("wrong current password %d code=%q", i+1, model.Code(err))
		}
	}
	if err := loginTestAttempt(t, fx, "erin", "wrong-password"); model.Code(err) != "invalid_credentials" {
		t.Fatalf("shared counter fourth login code=%q", model.Code(err))
	}
	fifth := fx.svc.ChangePassword(ctx, erin, ChangePasswordInput{CurrentPassword: "wrong-password", NewPassword: "NewPass123!"}, "", taskMeta())
	assertLoginPause(t, fifth, 30)
	current = current.Add(10 * time.Second)
	// During the wait password change is blocked without checking the current password.
	assertLoginPause(t, fx.svc.ChangePassword(ctx, erin, ChangePasswordInput{CurrentPassword: loginTestPassword, NewPassword: "NewPass123!"}, "", taskMeta()), 20)
	assertLoginPause(t, loginTestAttempt(t, fx, "erin", loginTestPassword), 20)
	if _, err := fx.svc.Login(ctx, LoginInput{Username: "erin", Password: loginTestPassword}, taskMeta()); model.Code(err) != "too_many_sign_ins" {
		t.Fatalf("login during wait code=%q", model.Code(err))
	}
	// After the wait a correct current password succeeds, resets and changes password.
	current = current.Add(20 * time.Second)
	if err := fx.svc.ChangePassword(ctx, erin, ChangePasswordInput{CurrentPassword: loginTestPassword, NewPassword: "NewPass123!"}, "", taskMeta()); err != nil {
		t.Fatalf("change password after wait: %v", err)
	}
	if _, ok := fx.svc.loginThrottle.entryForTest(accountThrottleKey(erin.ID)); ok {
		t.Fatal("erin throttle entry remained after successful password change")
	}
	if err := loginTestAttempt(t, fx, "erin", loginTestPassword); model.Code(err) != "invalid_credentials" {
		t.Fatalf("old password after change code=%q", model.Code(err))
	}
	if _, err := fx.svc.Login(ctx, LoginInput{Username: "erin", Password: "NewPass123!"}, taskMeta()); err != nil {
		t.Fatalf("new password login: %v", err)
	}
}

func TestLoginThrottleFiftyConcurrentAttemptsCheckAtMostFive(t *testing.T) {
	fx := newTaskTestFixture(t)
	ctx := context.Background()
	fx.svc.authNow = func() time.Time { return time.Date(2027, 1, 3, 12, 0, 0, 0, time.UTC) }
	createLoginTestUser(t, fx, "burst", "burst@example.test")
	var verifyCalls int32
	fx.svc.verifyPasswordHook = func(string, string) (bool, error) {
		atomic.AddInt32(&verifyCalls, 1)
		time.Sleep(30 * time.Millisecond)
		return false, nil
	}
	const attempts = 50
	start := make(chan struct{})
	results := make(chan error, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := fx.svc.Login(ctx, LoginInput{Username: "burst", Password: "wrong-password"}, taskMeta())
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	codes := map[string]int{}
	for err := range results {
		codes[model.Code(err)]++
		if model.Code(err) == "too_many_sign_ins" {
			assertLoginPause(t, err, 30)
		}
	}
	if got := atomic.LoadInt32(&verifyCalls); got != 5 {
		t.Fatalf("password checks = %d, want exactly 5", got)
	}
	if codes["invalid_credentials"] != 4 || codes["too_many_sign_ins"] != 46 {
		t.Fatalf("result codes = %v, want 4 invalid_credentials and 46 too_many_sign_ins", codes)
	}
	if got := auditActionCount(t, fx, "auth.login_paused"); got != 1 {
		t.Fatalf("login_paused entries = %d, want 1", got)
	}
}

func TestLoginThrottleFixedMaximumSize(t *testing.T) {
	t0 := time.Date(2027, 1, 4, 12, 0, 0, 0, time.UTC)
	throttle := newLoginThrottle(3)
	// Oldest account entry is NOT evicted while unknown-name entries exist.
	throttle.begin("user:1", t0)
	throttle.begin("name:old", t0.Add(time.Minute))
	throttle.begin("name:new", t0.Add(2*time.Minute))
	throttle.begin("name:trigger", t0.Add(3*time.Minute))
	if throttle.entryCount() != 3 {
		t.Fatalf("entries after full insert = %d, want 3", throttle.entryCount())
	}
	if _, ok := throttle.entryForTest("user:1"); !ok {
		t.Fatal("account entry was evicted while unknown-name entries existed")
	}
	if _, ok := throttle.entryForTest("name:old"); ok {
		t.Fatal("oldest unknown-name entry was not evicted")
	}
	for _, key := range []string{"name:new", "name:trigger", "user:1"} {
		if _, ok := throttle.entryForTest(key); !ok {
			t.Fatalf("entry %s missing after capacity eviction", key)
		}
	}
	// With no unknown names, the oldest account entry is evicted even when the
	// new entry is an unknown name.
	throttle = newLoginThrottle(2)
	throttle.begin("user:1", t0)
	throttle.begin("user:2", t0.Add(time.Minute))
	throttle.begin("name:new", t0.Add(2*time.Minute))
	if _, ok := throttle.entryForTest("user:1"); ok {
		t.Fatal("oldest account entry was not evicted when no unknown names existed")
	}
	for _, key := range []string{"user:2", "name:new"} {
		if _, ok := throttle.entryForTest(key); !ok {
			t.Fatalf("entry %s missing after account eviction", key)
		}
	}
	// All-account entries still evict oldest by lastAttempt, not insertion order.
	throttle = newLoginThrottle(2)
	throttle.begin("user:2", t0.Add(2*time.Minute))
	throttle.begin("user:1", t0)
	throttle.begin("user:3", t0.Add(3*time.Minute))
	if _, ok := throttle.entryForTest("user:1"); ok {
		t.Fatal("oldest account entry by time was not evicted")
	}
	if throttle.entryCount() != 2 {
		t.Fatalf("entries = %d, want 2", throttle.entryCount())
	}
	if defaultMax := newLoginThrottle(0).maxEntries; defaultMax != defaultLoginThrottleEntries || defaultMax <= 0 {
		t.Fatalf("default throttle maximum = %d", defaultMax)
	}
	// Idle-expired entries are pruned before evicting live entries.
	throttle = newLoginThrottle(3)
	throttle.begin("name:a", t0)
	throttle.begin("name:b", t0)
	throttle.begin("name:c", t0)
	throttle.begin("name:e", t0.Add(15*time.Minute))
	if _, ok := throttle.entryForTest("name:e"); !ok {
		t.Fatal("new entry missing after idle prune")
	}
	if throttle.entryCount() > 3 {
		t.Fatalf("entries = %d exceeds maximum", throttle.entryCount())
	}
}
