package service_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func digestBytes(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func uploadObject(t *testing.T, fx fixture, content []byte) string {
	t.Helper()
	digest := digestBytes(content)
	if _, err := fx.objects.Put(context.Background(), digest, bytes.NewReader(content)); err != nil {
		t.Fatalf("upload object: %v", err)
	}
	return digest
}

func setupTaskRepo(t *testing.T, fx fixture) model.Repository {
	t.Helper()
	ctx := context.Background()
	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{
		Slug: "project-a", Name: "Project A",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	allowDirectDefaultBranchCheckinsForProject(t, fx.db, project.ID)
	repo, err := fx.service.CreateRepository(ctx, fx.user, "project-a", service.CreateRepositoryInput{Slug: "repo-a"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	return repo
}

func mustCheckout(t *testing.T, fx fixture, actor model.User, repoID int64, paths ...string) service.CheckoutResult {
	t.Helper()
	result, err := fx.service.Checkout(context.Background(), actor, repoID, service.CheckoutInput{Paths: paths}, apiMeta())
	if err != nil {
		t.Fatalf("Checkout(%v): %v", paths, err)
	}
	return result
}

func mustRelease(t *testing.T, fx fixture, actor model.User, repoID int64, group string) service.LockReleaseResult {
	t.Helper()
	result, err := fx.service.ReleaseLockGroup(context.Background(), actor, repoID, group, apiMeta())
	if err != nil {
		t.Fatalf("ReleaseLockGroup(%s): %v", group, err)
	}
	return result
}

func TestCheckoutCheckinRoundTripWithFileLocksAndObjectStorage(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)

	content1 := []byte("hello\n")
	digest1 := uploadObject(t, fx, content1)
	checkout := mustCheckout(t, fx, fx.user, repo.ID, "docs/a.txt")
	if checkout.RepoID != repo.ID || checkout.ProjectID != repo.ProjectID || checkout.Branch != "main" ||
		checkout.BaseCommitSHA != "" || checkout.LockScope != "file" || checkout.LockGroupID == "" || len(checkout.Files) != 0 {
		t.Fatalf("unexpected initial checkout: %+v", checkout)
	}

	result1, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  "",
		IdempotencyKey: "intent-1",
		Changes:        []model.CheckinChange{{Path: "docs/a.txt", Action: "add", SHA256: digest1}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("Checkin add: %v", err)
	}
	if len(result1.CommitSHA) != 40 || result1.BaseCommitSHA != "" || result1.IdempotencyKey != "intent-1" ||
		len(result1.ChangedPaths) != 1 || result1.ChangedPaths[0] != "docs/a.txt" || result1.RequestHash == "" {
		t.Fatalf("unexpected checkin result: %+v", result1)
	}
	head, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || !exists || head != result1.CommitSHA {
		t.Fatalf("head = %q exists=%v err=%v", head, exists, err)
	}

	released := mustRelease(t, fx, fx.user, repo.ID, checkout.LockGroupID)
	if len(released.ReleasedPaths) != 1 || released.ReleasedPaths[0] != "docs/a.txt" {
		t.Fatalf("released = %+v", released)
	}

	checkout2 := mustCheckout(t, fx, fx.user, repo.ID, "docs/a.txt")
	if checkout2.BaseCommitSHA != result1.CommitSHA || len(checkout2.Files) != 1 {
		t.Fatalf("unexpected second checkout: %+v", checkout2)
	}
	file := checkout2.Files[0]
	if file.Path != "docs/a.txt" || file.SHA256 != digest1 || file.SizeBytes != int64(len(content1)) ||
		file.BaseCommitSHA != result1.CommitSHA || !file.Locked || !file.Writable ||
		file.LockID == nil || file.LockGroupID != checkout2.LockGroupID ||
		file.DownloadURL == "" || file.DownloadURL[:len("/api/v1/objects/")] != "/api/v1/objects/" {
		t.Fatalf("unexpected checkout file: %+v", file)
	}

	content2 := []byte("hello v2\n")
	digest2 := uploadObject(t, fx, content2)
	result2, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  result1.CommitSHA,
		IdempotencyKey: "intent-2",
		Changes:        []model.CheckinChange{{Path: "docs/a.txt", Action: "modify", SHA256: digest2}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("Checkin modify: %v", err)
	}
	if result2.CommitSHA == result1.CommitSHA || result2.BaseCommitSHA != result1.CommitSHA {
		t.Fatalf("unexpected modify result: %+v", result2)
	}
	mustRelease(t, fx, fx.user, repo.ID, checkout2.LockGroupID)

	checkout3 := mustCheckout(t, fx, fx.user, repo.ID, "docs/a.txt")
	if checkout3.BaseCommitSHA != result2.CommitSHA || len(checkout3.Files) != 1 ||
		checkout3.Files[0].SHA256 != digest2 || checkout3.Files[0].SizeBytes != int64(len(content2)) {
		t.Fatalf("unexpected third checkout: %+v", checkout3)
	}

	var acquired, releasedCount, checkins int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.lock_acquired' AND scope_id = ?`, repo.ID).Scan(&acquired); err != nil {
		t.Fatalf("count lock audits: %v", err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.lock_released' AND scope_id = ?`, repo.ID).Scan(&releasedCount); err != nil {
		t.Fatalf("count release audits: %v", err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.checkin' AND scope_id = ?`, repo.ID).Scan(&checkins); err != nil {
		t.Fatalf("count checkin audits: %v", err)
	}
	if acquired != 3 || releasedCount != 2 || checkins != 2 {
		t.Fatalf("audit counts acquired=%d released=%d checkins=%d", acquired, releasedCount, checkins)
	}
}

func TestCheckoutValidatesScopePathsAndLockConflicts(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	other, err := fx.store.CreateUser(ctx, "other", "other@parametron.local", false)
	if err != nil {
		t.Fatalf("second user: %v", err)
	}
	if _, err := fx.service.ReplaceTeamMembers(ctx, fx.user, "project-a", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{other.ID}}, apiMeta()); err != nil {
		t.Fatalf("assign other to mechanical: %v", err)
	}

	if _, err := fx.service.Checkout(ctx, fx.user, repo.ID, service.CheckoutInput{Scope: "bogus", Paths: []string{"a.txt"}}, apiMeta()); model.Code(err) != "unsupported_lock_scope" {
		t.Fatalf("scope code = %q, want unsupported_lock_scope", model.Code(err))
	}
	for _, paths := range [][]string{{}, {"../escape.txt"}, {"a.txt", "a.txt"}} {
		if _, err := fx.service.Checkout(ctx, fx.user, repo.ID, service.CheckoutInput{Paths: paths}, apiMeta()); model.Code(err) != "invalid_path" {
			t.Fatalf("paths %v: code = %q, want invalid_path", paths, model.Code(err))
		}
	}

	checkout := mustCheckout(t, fx, fx.user, repo.ID, "a.txt", "b.txt")
	_, err = fx.service.Checkout(ctx, other, repo.ID, service.CheckoutInput{Paths: []string{"c.txt", "a.txt"}}, apiMeta())
	if model.Code(err) != "lock_conflict" {
		t.Fatalf("conflict code = %q, want lock_conflict (err=%v)", model.Code(err), err)
	}
	var domainErr *model.Error
	if !errors.As(err, &domainErr) || domainErr.Details["path"] != "a.txt" || domainErr.Details["lockGroupId"] != checkout.LockGroupID {
		t.Fatalf("conflict details = %+v", domainErr)
	}
	// all-or-nothing: c.txt stays free.
	mustCheckout(t, fx, other, repo.ID, "c.txt")

	if _, err := fx.service.ReleaseLockGroup(ctx, other, repo.ID, checkout.LockGroupID, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("foreign release code = %q, want forbidden", model.Code(err))
	}
	mustRelease(t, fx, fx.user, repo.ID, checkout.LockGroupID)
	if _, err := fx.service.ReleaseLockGroup(ctx, fx.user, repo.ID, checkout.LockGroupID, apiMeta()); model.Code(err) != "not_found" {
		t.Fatalf("second release code = %q, want not_found", model.Code(err))
	}
}

func TestCheckinStaleBaseDisjointRebaseAndOverlapConflict(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)

	initDigest := uploadObject(t, fx, []byte("init\n"))
	checkoutInit := mustCheckout(t, fx, fx.user, repo.ID, "docs/init.txt")
	initResult, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		IdempotencyKey: "intent-init",
		Changes:        []model.CheckinChange{{Path: "docs/init.txt", Action: "add", SHA256: initDigest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("initial checkin: %v", err)
	}
	mustRelease(t, fx, fx.user, repo.ID, checkoutInit.LockGroupID)

	digestA := uploadObject(t, fx, []byte("alpha\n"))
	digestB := uploadObject(t, fx, []byte("beta\n"))
	checkoutA := mustCheckout(t, fx, fx.user, repo.ID, "src/a.txt")
	checkoutB := mustCheckout(t, fx, fx.user, repo.ID, "src/b.txt")
	resultA, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  initResult.CommitSHA,
		IdempotencyKey: "intent-a",
		Changes:        []model.CheckinChange{{Path: "src/a.txt", Action: "add", SHA256: digestA}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("checkin a: %v", err)
	}
	resultB, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  initResult.CommitSHA,
		IdempotencyKey: "intent-b",
		Changes:        []model.CheckinChange{{Path: "src/b.txt", Action: "add", SHA256: digestB}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("checkin b (disjoint stale base): %v", err)
	}
	if resultB.CommitSHA == resultA.CommitSHA {
		t.Fatal("expected distinct commits")
	}
	head, _, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || head != resultB.CommitSHA {
		t.Fatalf("head = %q err=%v, want %q", head, err, resultB.CommitSHA)
	}
	ancestor, err := gitstore.IsAncestor(ctx, repoDir, resultA.CommitSHA, resultB.CommitSHA)
	if err != nil || !ancestor {
		t.Fatalf("disjoint stale-base commit must build on current head: ancestor=%v err=%v", ancestor, err)
	}
	paths, err := gitstore.ListTreePaths(ctx, repoDir, resultB.CommitSHA)
	if err != nil || len(paths) != 3 || paths[0] != "docs/init.txt" || paths[1] != "src/a.txt" || paths[2] != "src/b.txt" {
		t.Fatalf("tree paths = %v, %v", paths, err)
	}
	mustRelease(t, fx, fx.user, repo.ID, checkoutA.LockGroupID)
	mustRelease(t, fx, fx.user, repo.ID, checkoutB.LockGroupID)

	// Overlapping stale base: lock drops, another actor changes the path, then
	// the original actor checks in against the old base.
	other, err := fx.store.EnsureBootstrapUser(ctx, "other", "other@parametron.local")
	if err != nil {
		t.Fatalf("second user: %v", err)
	}
	original := mustCheckout(t, fx, fx.user, repo.ID, "src/shared.txt")
	mustRelease(t, fx, fx.user, repo.ID, original.LockGroupID)

	digestShared2 := uploadObject(t, fx, []byte("shared v2\n"))
	otherCheckout := mustCheckout(t, fx, other, repo.ID, "src/shared.txt")
	otherResult, err := fx.service.Checkin(ctx, other, repo.ID, service.CheckinInput{
		BaseCommitSHA:  resultB.CommitSHA,
		IdempotencyKey: "intent-shared-other",
		Changes:        []model.CheckinChange{{Path: "src/shared.txt", Action: "add", SHA256: digestShared2}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("other checkin: %v", err)
	}
	mustRelease(t, fx, other, repo.ID, otherCheckout.LockGroupID)

	digestShared3 := uploadObject(t, fx, []byte("shared v3\n"))
	_, err = fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  resultB.CommitSHA,
		IdempotencyKey: "intent-shared-original",
		Changes:        []model.CheckinChange{{Path: "src/shared.txt", Action: "modify", SHA256: digestShared3}},
	}, apiMeta())
	if model.Code(err) != "stale_base" {
		t.Fatalf("overlapping stale base code = %q, want stale_base (err=%v)", model.Code(err), err)
	}
	var domainErr *model.Error
	if !errors.As(err, &domainErr) || domainErr.Details["current_head"] != otherResult.CommitSHA {
		t.Fatalf("stale base details = %+v", domainErr)
	}
	if head, _, _ := gitstore.Head(ctx, repoDir, "main"); head != otherResult.CommitSHA {
		t.Fatalf("head changed after rejected checkin: %q", head)
	}
}

func TestCheckinIdempotencyAndValidationErrors(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)

	digest1 := uploadObject(t, fx, []byte("first\n"))
	checkout := mustCheckout(t, fx, fx.user, repo.ID, "docs/a.txt")
	input := service.CheckinInput{
		IdempotencyKey: "intent-1",
		Changes:        []model.CheckinChange{{Path: "docs/a.txt", Action: "add", SHA256: digest1}},
	}
	first, err := fx.service.Checkin(ctx, fx.user, repo.ID, input, apiMeta())
	if err != nil {
		t.Fatalf("Checkin: %v", err)
	}
	replay, err := fx.service.Checkin(ctx, fx.user, repo.ID, input, apiMeta())
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if !reflect.DeepEqual(replay, first) {
		t.Fatalf("replay result %+v != first %+v", replay, first)
	}
	var checkinAudits int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.checkin' AND scope_id = ?`, repo.ID).Scan(&checkinAudits); err != nil {
		t.Fatalf("count audits: %v", err)
	}
	if checkinAudits != 1 {
		t.Fatalf("repo.checkin audit count = %d, want 1", checkinAudits)
	}

	changed := input
	changed.Changes = []model.CheckinChange{{Path: "docs/a.txt", Action: "modify", SHA256: digest1}}
	if _, err := fx.service.Checkin(ctx, fx.user, repo.ID, changed, apiMeta()); model.Code(err) != "request_hash_mismatch" {
		t.Fatalf("different request with same key code = %q, want request_hash_mismatch", model.Code(err))
	}
	withWrongHash := input
	withWrongHash.RequestHash = "deadbeef"
	if _, err := fx.service.Checkin(ctx, fx.user, repo.ID, withWrongHash, apiMeta()); model.Code(err) != "request_hash_mismatch" {
		t.Fatalf("wrong request_hash code = %q, want request_hash_mismatch", model.Code(err))
	}
	mustRelease(t, fx, fx.user, repo.ID, checkout.LockGroupID)

	validationCases := []struct {
		name  string
		input service.CheckinInput
		code  string
	}{
		{"empty changes", service.CheckinInput{IdempotencyKey: "k", Changes: nil}, "invalid_change"},
		{"bad key", service.CheckinInput{IdempotencyKey: "bad key!", Changes: []model.CheckinChange{{Path: "x.txt", Action: "add", SHA256: digest1}}}, "invalid_idempotency_key"},
		{"bad base", service.CheckinInput{BaseCommitSHA: "xyz", IdempotencyKey: "k", Changes: []model.CheckinChange{{Path: "x.txt", Action: "add", SHA256: digest1}}}, "invalid_base_commit"},
		{"bad path", service.CheckinInput{IdempotencyKey: "k", Changes: []model.CheckinChange{{Path: "../x.txt", Action: "add", SHA256: digest1}}}, "invalid_path"},
		{"duplicate path", service.CheckinInput{IdempotencyKey: "k", Changes: []model.CheckinChange{{Path: "x.txt", Action: "add", SHA256: digest1}, {Path: "x.txt", Action: "add", SHA256: digest1}}}, "invalid_change"},
		{"bad action", service.CheckinInput{IdempotencyKey: "k", Changes: []model.CheckinChange{{Path: "x.txt", Action: "move", SHA256: digest1}}}, "invalid_change"},
		{"delete with sha", service.CheckinInput{IdempotencyKey: "k", Changes: []model.CheckinChange{{Path: "x.txt", Action: "delete", SHA256: digest1}}}, "invalid_change"},
		{"bad sha", service.CheckinInput{IdempotencyKey: "k", Changes: []model.CheckinChange{{Path: "x.txt", Action: "add", SHA256: "bad"}}}, "invalid_sha256"},
	}
	for _, tc := range validationCases {
		if _, err := fx.service.Checkin(ctx, fx.user, repo.ID, tc.input, apiMeta()); model.Code(err) != tc.code {
			t.Fatalf("%s: code = %q, want %q (err=%v)", tc.name, model.Code(err), tc.code, err)
		}
	}

	// Lock not held after release.
	missingDigest := uploadObject(t, fx, []byte("unlocked\n"))
	unlockedCheckout := mustCheckout(t, fx, fx.user, repo.ID, "unlocked.txt")
	mustRelease(t, fx, fx.user, repo.ID, unlockedCheckout.LockGroupID)
	_, err = fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  first.CommitSHA,
		IdempotencyKey: "intent-unlocked",
		Changes:        []model.CheckinChange{{Path: "unlocked.txt", Action: "add", SHA256: missingDigest}},
	}, apiMeta())
	if model.Code(err) != "lock_not_held" {
		t.Fatalf("unlocked path code = %q, want lock_not_held", model.Code(err))
	}

	// Missing object.
	missingObjectSHA := digestBytes([]byte("never uploaded"))
	missingCheckout := mustCheckout(t, fx, fx.user, repo.ID, "missing.txt")
	_, err = fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  first.CommitSHA,
		IdempotencyKey: "intent-missing-object",
		Changes:        []model.CheckinChange{{Path: "missing.txt", Action: "add", SHA256: missingObjectSHA}},
	}, apiMeta())
	if model.Code(err) != "missing_object" {
		t.Fatalf("missing object code = %q, want missing_object", model.Code(err))
	}
	if _, err := fx.store.GetCheckinIntent(ctx, "intent-missing-object"); model.Code(err) != "not_found" {
		t.Fatalf("missing-object checkin must not prepare an intent; code=%q", model.Code(err))
	}
	mustRelease(t, fx, fx.user, repo.ID, missingCheckout.LockGroupID)

	// Action/state mismatches.
	addExisting := mustCheckout(t, fx, fx.user, repo.ID, "docs/a.txt")
	_, err = fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  first.CommitSHA,
		IdempotencyKey: "intent-exists",
		Changes:        []model.CheckinChange{{Path: "docs/a.txt", Action: "add", SHA256: digest1}},
	}, apiMeta())
	if model.Code(err) != "path_exists" {
		t.Fatalf("add existing code = %q, want path_exists", model.Code(err))
	}
	mustRelease(t, fx, fx.user, repo.ID, addExisting.LockGroupID)

	modifyMissing := mustCheckout(t, fx, fx.user, repo.ID, "ghost.txt")
	_, err = fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  first.CommitSHA,
		IdempotencyKey: "intent-ghost",
		Changes:        []model.CheckinChange{{Path: "ghost.txt", Action: "modify", SHA256: digest1}},
	}, apiMeta())
	if model.Code(err) != "path_not_found" {
		t.Fatalf("modify missing code = %q, want path_not_found", model.Code(err))
	}
	mustRelease(t, fx, fx.user, repo.ID, modifyMissing.LockGroupID)
}

func TestCheckinDeleteFlow(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	digest := uploadObject(t, fx, []byte("to delete\n"))
	checkout := mustCheckout(t, fx, fx.user, repo.ID, "docs/a.txt")
	addResult, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		IdempotencyKey: "intent-add",
		Changes:        []model.CheckinChange{{Path: "docs/a.txt", Action: "add", SHA256: digest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("checkin add: %v", err)
	}
	mustRelease(t, fx, fx.user, repo.ID, checkout.LockGroupID)

	deleteCheckout := mustCheckout(t, fx, fx.user, repo.ID, "docs/a.txt")
	deleteResult, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  addResult.CommitSHA,
		IdempotencyKey: "intent-delete",
		Changes:        []model.CheckinChange{{Path: "docs/a.txt", Action: "delete"}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("checkin delete: %v", err)
	}
	mustRelease(t, fx, fx.user, repo.ID, deleteCheckout.LockGroupID)
	checkoutAfter := mustCheckout(t, fx, fx.user, repo.ID, "docs/a.txt")
	if checkoutAfter.BaseCommitSHA != deleteResult.CommitSHA || len(checkoutAfter.Files) != 0 {
		t.Fatalf("checkout after delete = %+v", checkoutAfter)
	}
	paths, err := gitstore.ListTreePaths(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), deleteResult.CommitSHA)
	if err != nil || len(paths) != 0 {
		t.Fatalf("tree paths after delete = %v, %v", paths, err)
	}
}

func TestConcurrentDisjointLockCheckinsSerializeBranchRef(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)

	initDigest := uploadObject(t, fx, []byte("init\n"))
	initCheckout := mustCheckout(t, fx, fx.user, repo.ID, "docs/init.txt")
	initResult, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		IdempotencyKey: "intent-init",
		Changes:        []model.CheckinChange{{Path: "docs/init.txt", Action: "add", SHA256: initDigest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("initial checkin: %v", err)
	}
	mustRelease(t, fx, fx.user, repo.ID, initCheckout.LockGroupID)

	digestA := uploadObject(t, fx, []byte("alpha\n"))
	digestB := uploadObject(t, fx, []byte("beta\n"))
	checkoutA := mustCheckout(t, fx, fx.user, repo.ID, "src/a.txt")
	checkoutB := mustCheckout(t, fx, fx.user, repo.ID, "src/b.txt")

	type outcome struct {
		result service.CheckinResult
		err    error
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup
	inputs := []service.CheckinInput{
		{BaseCommitSHA: initResult.CommitSHA, IdempotencyKey: "intent-a", Changes: []model.CheckinChange{{Path: "src/a.txt", Action: "add", SHA256: digestA}}},
		{BaseCommitSHA: initResult.CommitSHA, IdempotencyKey: "intent-b", Changes: []model.CheckinChange{{Path: "src/b.txt", Action: "add", SHA256: digestB}}},
	}
	for _, input := range inputs {
		wg.Add(1)
		go func(in service.CheckinInput) {
			defer wg.Done()
			result, err := fx.service.Checkin(ctx, fx.user, repo.ID, in, apiMeta())
			results <- outcome{result: result, err: err}
		}(input)
	}
	wg.Wait()
	close(results)
	outcomes := make([]outcome, 0, 2)
	for o := range results {
		outcomes = append(outcomes, o)
	}
	for _, o := range outcomes {
		if o.err != nil {
			t.Fatalf("concurrent checkin failed: %v", o.err)
		}
	}
	if outcomes[0].result.CommitSHA == outcomes[1].result.CommitSHA {
		t.Fatal("concurrent checkins produced the same commit")
	}
	head, _, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	paths, err := gitstore.ListTreePaths(ctx, repoDir, head)
	if err != nil || len(paths) != 3 {
		t.Fatalf("tree paths at head = %v, %v", paths, err)
	}
	want := map[string]bool{"docs/init.txt": true, "src/a.txt": true, "src/b.txt": true}
	for _, path := range paths {
		if !want[path] {
			t.Fatalf("unexpected path %q in %v", path, paths)
		}
	}
	var checkinAudits int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.checkin' AND scope_id = ?`, repo.ID).Scan(&checkinAudits); err != nil {
		t.Fatalf("count audits: %v", err)
	}
	if checkinAudits != 3 {
		t.Fatalf("repo.checkin audit count = %d, want 3", checkinAudits)
	}
	mustRelease(t, fx, fx.user, repo.ID, checkoutA.LockGroupID)
	mustRelease(t, fx, fx.user, repo.ID, checkoutB.LockGroupID)
}

func TestObjectUploadPresignPutAndDownload(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	content := []byte("object payload\n")
	digest := digestBytes(content)

	target, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digest, int64(len(content)))
	if err != nil {
		t.Fatalf("CreateUploadTarget: %v", err)
	}
	if target.SHA256 != digest || target.SizeBytes != int64(len(content)) || target.AlreadyPresent || target.ExpiresAt == "" {
		t.Fatalf("unexpected target: %+v", target)
	}
	parsed, err := url.Parse(target.UploadURL)
	if err != nil {
		t.Fatalf("parse upload url: %v", err)
	}
	query := parsed.Query()
	if _, err := fx.service.PutObject(ctx, digest, query.Get("size"), query.Get("expires"), query.Get("signature"), bytes.NewReader(content)); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	stored, err := fx.objects.Read(ctx, digest)
	if err != nil || !bytes.Equal(stored, content) {
		t.Fatalf("stored object mismatch: %q, %v", stored, err)
	}

	targetAgain, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digest, int64(len(content)))
	if err != nil || !targetAgain.AlreadyPresent {
		t.Fatalf("second target = %+v, %v", targetAgain, err)
	}
	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digest, int64(len(content))+1); model.Code(err) != "object_conflict" {
		t.Fatalf("size conflict code = %q, want object_conflict", model.Code(err))
	}

	expires, signature := fx.presigner.Sign("GET", digest, time.Now().UTC())
	reader, info, err := fx.service.OpenObject(ctx, digest, strconv.FormatInt(expires, 10), signature)
	if err != nil {
		t.Fatalf("OpenObject: %v", err)
	}
	buf := new(bytes.Buffer)
	if _, err := buf.ReadFrom(reader); err != nil {
		t.Fatalf("read download: %v", err)
	}
	_ = reader.Close()
	if !bytes.Equal(buf.Bytes(), content) || info.SizeBytes != int64(len(content)) {
		t.Fatalf("downloaded mismatch: %q info=%+v", buf.Bytes(), info)
	}
	if _, _, err := fx.service.OpenObject(ctx, digest, strconv.FormatInt(expires, 10), signature+"00"); model.Code(err) != "invalid_presigned_url" {
		t.Fatalf("tampered download code = %q, want invalid_presigned_url", model.Code(err))
	}
	badDigest := digestBytes([]byte("expected"))
	badTarget, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, badDigest, int64(len("expected")))
	if err != nil {
		t.Fatalf("CreateUploadTarget bad digest: %v", err)
	}
	badURL, _ := url.Parse(badTarget.UploadURL)
	if _, err := fx.service.PutObject(ctx, badDigest, badURL.Query().Get("size"), badURL.Query().Get("expires"), badURL.Query().Get("signature"), bytes.NewReader([]byte("actual!!"))); model.Code(err) != "digest_mismatch" {
		t.Fatalf("digest mismatch code = %q, want digest_mismatch", model.Code(err))
	}
	if _, err := fx.objects.Stat(ctx, badDigest); !errors.Is(err, objstore.ErrObjectNotFound) {
		t.Fatalf("mismatched upload created object; err=%v", err)
	}

	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, 9999, digest, 1); model.Code(err) != "not_found" {
		t.Fatalf("unknown repo code = %q, want not_found", model.Code(err))
	}
	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, "bad", 1); model.Code(err) != "invalid_sha256" {
		t.Fatalf("bad sha code = %q, want invalid_sha256", model.Code(err))
	}
	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digest, -1); model.Code(err) != "invalid_request" {
		t.Fatalf("negative size code = %q, want invalid_request", model.Code(err))
	}
}

func TestRecoveryReconcilesStaleIntentsLocksAndOrphans(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-10 * time.Minute)

	// (a) Stale prepared intent whose Git commit already exists.
	recoveredContent := []byte("recovered\n")
	recoveredDigest := uploadObject(t, fx, recoveredContent)
	mustCheckout(t, fx, fx.user, repo.ID, "recovered.txt")
	if err := fx.store.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "recover-with-commit", RepoID: repo.ID, RequestHash: "hash-recovered",
		BaseCommitSHA: "",
		ChangesJSON:   `[{"path":"recovered.txt","action":"add","sha256":"` + recoveredDigest + `"}]`,
		Changes:       []model.CheckinChange{{Path: "recovered.txt", Action: "add", SHA256: recoveredDigest}},
		ActorID:       fx.user.ID, Origin: "api", IPAddress: "127.0.0.1", Now: old,
	}); err != nil {
		t.Fatalf("seed prepared intent: %v", err)
	}
	commitSHA, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
		RepoDir: repoDir, Parent: "", IdempotencyKey: "recover-with-commit", AuthorDate: old,
		Changes: []gitstore.CommitChange{{Path: "recovered.txt", Action: "add", Content: recoveredContent, SHA256: recoveredDigest}},
	})
	if err != nil {
		t.Fatalf("BuildCommit: %v", err)
	}
	if err := gitstore.UpdateRefCAS(ctx, repoDir, "main", commitSHA, ""); err != nil {
		t.Fatalf("UpdateRefCAS: %v", err)
	}

	// (b) Stale prepared intent with no Git commit -> failed.
	neverContent := []byte("never\n")
	neverDigest := uploadObject(t, fx, neverContent)
	mustCheckout(t, fx, fx.user, repo.ID, "never.txt")
	if err := fx.store.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "recover-without-commit", RepoID: repo.ID, RequestHash: "hash-never",
		BaseCommitSHA: commitSHA,
		ChangesJSON:   `[{"path":"never.txt","action":"add","sha256":"` + neverDigest + `"}]`,
		Changes:       []model.CheckinChange{{Path: "never.txt", Action: "add", SHA256: neverDigest}},
		ActorID:       fx.user.ID, Origin: "api", IPAddress: "127.0.0.1", Now: old,
	}); err != nil {
		t.Fatalf("seed never intent: %v", err)
	}

	// (c) Expired lock row.
	if _, err := fx.store.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: fx.user.ID, LockGroupID: "expired", Paths: []string{"expired.txt"},
		ExpiresAt: &old, Origin: "api", Now: old.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("seed expired lock: %v", err)
	}

	// (d) Orphan objects: one old (deletable), one recent (grace-retained).
	orphanContent := []byte("orphan\n")
	orphanDigest := uploadObject(t, fx, orphanContent)
	recentContent := []byte("recent\n")
	recentDigest := uploadObject(t, fx, recentContent)
	orphanPath := filepath.Join(fx.objRoot, orphanDigest[:2], orphanDigest)
	orphanAge := now.Add(-2 * time.Hour)
	if err := os.Chtimes(orphanPath, orphanAge, orphanAge); err != nil {
		t.Fatalf("age orphan object: %v", err)
	}

	result, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: now, IntentStaleAfter: time.Minute, OrphanGrace: time.Hour,
	})
	if err != nil {
		t.Fatalf("RunRecovery: %v", err)
	}
	if result.ExpiredLocks != 1 || result.IntentsCommitted != 1 || result.IntentsFailed != 1 || result.OrphanObjectsDeleted != 1 {
		t.Fatalf("recovery result = %+v", result)
	}

	committed, err := fx.store.GetCheckinIntent(ctx, "recover-with-commit")
	if err != nil || committed.Status != "committed" || committed.CommitSHA != commitSHA {
		t.Fatalf("recovered intent = %+v, %v", committed, err)
	}
	failed, err := fx.store.GetCheckinIntent(ctx, "recover-without-commit")
	if err != nil || failed.Status != "failed" {
		t.Fatalf("failed intent = %+v, %v", failed, err)
	}
	var lfsCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM lfs_objects WHERE repo_id = ? AND sha256 = ?`, repo.ID, recoveredDigest).Scan(&lfsCount); err != nil {
		t.Fatalf("count lfs: %v", err)
	}
	if lfsCount != 1 {
		t.Fatalf("recovered lfs row count = %d, want 1", lfsCount)
	}
	if _, err := fx.objects.Stat(ctx, orphanDigest); !errors.Is(err, objstore.ErrObjectNotFound) {
		t.Fatalf("old orphan should be deleted; err=%v", err)
	}
	if _, err := fx.objects.Stat(ctx, recentDigest); err != nil {
		t.Fatalf("recent unreferenced object should be retained by grace: %v", err)
	}
	active, err := fx.store.ActiveLocksForRepoOwner(ctx, repo.ID, fx.user.ID, now)
	if err != nil {
		t.Fatalf("active locks: %v", err)
	}
	for _, lock := range active {
		if lock.Path == "expired.txt" {
			t.Fatalf("expired lock still active: %+v", lock)
		}
	}
}
