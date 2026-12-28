package service_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func groupLockMap(t *testing.T, fx fixture, repoID int64, groupID string) map[string]model.FileLock {
	t.Helper()
	locks, err := fx.store.GetLockGroup(context.Background(), repoID, groupID)
	if err != nil {
		t.Fatalf("GetLockGroup: %v", err)
	}
	result := make(map[string]model.FileLock, len(locks))
	for _, lock := range locks {
		result[lock.Path] = lock
	}
	return result
}

func TestCheckoutAndAppendReturnLockExpiryAndRespectScope(t *testing.T) {
	t.Run("configured lease and file scope", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, mainCommit := prFixture(t)
		ctx := context.Background()
		if _, err := fx.service.IngestDependencyGraph(ctx, owner, repo.ID, service.DependencyGraphInput{
			CommitSHA: mainCommit, Source: "local_checkin",
			Edges: []model.DependencyEdge{{Path: "docs/request.txt", DependsOn: []string{"docs/child.txt"}}},
		}, apiMeta()); err != nil {
			t.Fatalf("IngestDependencyGraph: %v", err)
		}
		base, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
		if err != nil {
			t.Fatalf("Checkout: %v", err)
		}
		if base.LockExpiresAt == nil || *base.LockExpiresAt == "" {
			t.Fatalf("checkout lock_expires_at missing: %+v", base)
		}
		baseLocks := groupLockMap(t, fx, repo.ID, base.LockGroupID)
		if len(baseLocks) != 1 || baseLocks["docs/a.txt"].ExpiresAt == nil || *baseLocks["docs/a.txt"].ExpiresAt != *base.LockExpiresAt {
			t.Fatalf("checkout expiry mismatch: result=%v locks=%+v", *base.LockExpiresAt, baseLocks)
		}

		// Heartbeat extends all locks and its response matches stored expiry.
		heartbeat, err := fx.service.HeartbeatLocks(ctx, alice, repo.ID, service.LockHeartbeatInput{LockGroupID: base.LockGroupID}, apiMeta())
		if err != nil || heartbeat.ExpiresAt == nil {
			t.Fatalf("HeartbeatLocks = %+v err=%v", heartbeat, err)
		}
		afterHeartbeat := groupLockMap(t, fx, repo.ID, base.LockGroupID)
		if afterHeartbeat["docs/a.txt"].ExpiresAt == nil || *afterHeartbeat["docs/a.txt"].ExpiresAt != *heartbeat.ExpiresAt {
			t.Fatalf("heartbeat expiry mismatch: response=%v lock=%+v", *heartbeat.ExpiresAt, afterHeartbeat["docs/a.txt"])
		}

		// File-scope append only adds explicitly requested paths (no graph
		// expansion), uses the group's current expiry, and allows new paths.
		appended, err := fx.service.CheckoutAppend(ctx, alice, repo.ID, service.CheckoutAppendInput{
			LockGroupID: base.LockGroupID, Branch: "main", Paths: []string{"docs/request.txt", "docs/not-yet.txt"},
		}, apiMeta())
		if err != nil {
			t.Fatalf("file scope append: %v", err)
		}
		if appended.LockExpiresAt == nil || *appended.LockExpiresAt != *heartbeat.ExpiresAt || appended.LockScope != "file" {
			t.Fatalf("append expiry/scope = %+v, want expiry %s scope file", appended, *heartbeat.ExpiresAt)
		}
		groupLocks := groupLockMap(t, fx, repo.ID, base.LockGroupID)
		if len(groupLocks) != 3 {
			t.Fatalf("file append lock paths = %+v, want docs/a, docs/request, docs/not-yet", groupLocks)
		}
		if _, exists := groupLocks["docs/child.txt"]; exists {
			t.Fatal("file-scope append expanded dependency graph")
		}
		for path, lock := range groupLocks {
			if lock.ExpiresAt == nil || *lock.ExpiresAt != *heartbeat.ExpiresAt {
				t.Fatalf("group lock %s expiry=%v want %s", path, lock.ExpiresAt, *heartbeat.ExpiresAt)
			}
		}
		// Duplicate requested files create no duplicate rows and keep expiry.
		duplicate, err := fx.service.CheckoutAppend(ctx, alice, repo.ID, service.CheckoutAppendInput{
			LockGroupID: base.LockGroupID, Paths: []string{"docs/a.txt", "docs/not-yet.txt"},
		}, apiMeta())
		if err != nil {
			t.Fatalf("duplicate append: %v", err)
		}
		if duplicate.LockExpiresAt == nil || *duplicate.LockExpiresAt != *heartbeat.ExpiresAt {
			t.Fatalf("duplicate append expiry = %+v", duplicate.LockExpiresAt)
		}
		if len(groupLockMap(t, fx, repo.ID, base.LockGroupID)) != 3 {
			t.Fatal("duplicate append created duplicate lock rows")
		}
		mustRelease(t, fx, alice, repo.ID, base.LockGroupID)
	})

	t.Run("dependency scope preserves graph expansion and expiry", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, mainCommit := prFixture(t)
		ctx := context.Background()
		if _, err := fx.service.IngestDependencyGraph(ctx, owner, repo.ID, service.DependencyGraphInput{
			CommitSHA: mainCommit, Source: "local_checkin",
			Edges: []model.DependencyEdge{
				{Path: "docs/a.txt", DependsOn: []string{"docs/a-dep.txt"}},
				{Path: "docs/request.txt", DependsOn: []string{"docs/r-dep.txt"}},
			},
		}, apiMeta()); err != nil {
			t.Fatalf("IngestDependencyGraph: %v", err)
		}
		base, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
			Scope: "dependencies", Paths: []string{"docs/a.txt"},
		}, apiMeta())
		if err != nil || base.LockExpiresAt == nil {
			t.Fatalf("dependency checkout = %+v err=%v", base, err)
		}
		appended, err := fx.service.CheckoutAppend(ctx, alice, repo.ID, service.CheckoutAppendInput{
			LockGroupID: base.LockGroupID, Branch: "main", Paths: []string{"docs/request.txt"},
		}, apiMeta())
		if err != nil {
			t.Fatalf("dependency append: %v", err)
		}
		if appended.LockExpiresAt == nil || *appended.LockExpiresAt != *base.LockExpiresAt || appended.LockScope != "dependencies" {
			t.Fatalf("dependency append expiry/scope = %+v", appended)
		}
		locks := groupLockMap(t, fx, repo.ID, base.LockGroupID)
		for _, path := range []string{"docs/a.txt", "docs/a-dep.txt", "docs/request.txt", "docs/r-dep.txt"} {
			lock, ok := locks[path]
			if !ok || lock.ExpiresAt == nil || *lock.ExpiresAt != *base.LockExpiresAt {
				t.Fatalf("dependency group lock %s = %+v", path, lock)
			}
		}
		mustRelease(t, fx, alice, repo.ID, base.LockGroupID)
	})

	t.Run("null lease returns null expiry", func(t *testing.T) {
		fx, owner, alice, _, _, _, project, repo, _ := prFixture(t)
		ctx := context.Background()
		files, err := policypkg.DefaultTemplateFiles()
		if err != nil {
			t.Fatalf("DefaultTemplateFiles: %v", err)
		}
		lockPolicy := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: null", 1)
		_ = updateConfigFile(t, fx, owner, project.ConfigRepoID, "policies/lock.yaml", []byte(lockPolicy), "null-lease-expiry")
		base, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
		if err != nil {
			t.Fatalf("null lease checkout: %v", err)
		}
		if base.LockExpiresAt != nil {
			t.Fatalf("null lease checkout expiry = %v, want nil", *base.LockExpiresAt)
		}
		appended, err := fx.service.CheckoutAppend(ctx, alice, repo.ID, service.CheckoutAppendInput{
			LockGroupID: base.LockGroupID, Paths: []string{"docs/new.txt"},
		}, apiMeta())
		if err != nil {
			t.Fatalf("null lease append: %v", err)
		}
		if appended.LockExpiresAt != nil {
			t.Fatalf("null lease append expiry = %v, want nil", *appended.LockExpiresAt)
		}
		for path, lock := range groupLockMap(t, fx, repo.ID, base.LockGroupID) {
			if lock.ExpiresAt != nil {
				t.Fatalf("null lease lock %s expiry = %v, want nil", path, *lock.ExpiresAt)
			}
		}
		mustRelease(t, fx, alice, repo.ID, base.LockGroupID)
	})
}

func TestCheckoutAppendPreservesHeartbeatExtensionInsideTransaction(t *testing.T) {
	fx, _, alice, _, _, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	base, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
	if err != nil || base.LockExpiresAt == nil {
		t.Fatalf("base checkout = %+v err=%v", base, err)
	}
	oldExpiry := *base.LockExpiresAt
	var heartbeatExpiry string
	var heartbeatErr error
	hookCalls := 0
	service.SetCheckoutAppendPreStoreHookForTest(fx.service, func() {
		hookCalls++
		heartbeat, err := fx.service.HeartbeatLocks(ctx, alice, repo.ID, service.LockHeartbeatInput{LockGroupID: base.LockGroupID}, apiMeta())
		if err != nil {
			heartbeatErr = err
			return
		}
		if heartbeat.ExpiresAt != nil {
			heartbeatExpiry = *heartbeat.ExpiresAt
		}
	})
	defer service.SetCheckoutAppendPreStoreHookForTest(fx.service, nil)
	appended, err := fx.service.CheckoutAppend(ctx, alice, repo.ID, service.CheckoutAppendInput{
		LockGroupID: base.LockGroupID, Paths: []string{"docs/after-heartbeat.txt"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("append with heartbeat hook: %v", err)
	}
	if heartbeatErr != nil || hookCalls != 1 || heartbeatExpiry == "" {
		t.Fatalf("heartbeat hook calls=%d expiry=%q err=%v", hookCalls, heartbeatExpiry, heartbeatErr)
	}
	if heartbeatExpiry == oldExpiry {
		t.Fatal("test expected heartbeat to extend the group expiry")
	}
	if appended.LockExpiresAt == nil || *appended.LockExpiresAt != heartbeatExpiry {
		got := "<nil>"
		if appended.LockExpiresAt != nil {
			got = *appended.LockExpiresAt
		}
		t.Fatalf("append response expiry=%q want heartbeat expiry %q", got, heartbeatExpiry)
	}
	locks := groupLockMap(t, fx, repo.ID, base.LockGroupID)
	if len(locks) != 2 {
		t.Fatalf("group locks = %+v, want 2", locks)
	}
	for path, lock := range locks {
		if lock.ExpiresAt == nil || *lock.ExpiresAt != heartbeatExpiry {
			t.Fatalf("lock %s expiry=%v want heartbeat %q", path, lock.ExpiresAt, heartbeatExpiry)
		}
	}
	mustRelease(t, fx, alice, repo.ID, base.LockGroupID)
}

func TestCheckoutAppendConflictExpiryAndGroupLifecycle(t *testing.T) {
	fx, owner, alice, bob, _, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	base, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
	if err != nil || base.LockExpiresAt == nil {
		t.Fatalf("base checkout = %+v err=%v", base, err)
	}
	baseExpiry := *base.LockExpiresAt
	aliceLock, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/b.txt"}}, apiMeta())
	if err != nil {
		t.Fatalf("alice lock: %v", err)
	}

	// Non-partial conflict adds no files and leaves existing locks untouched.
	_, err = fx.service.CheckoutAppend(ctx, owner, repo.ID, service.CheckoutAppendInput{
		LockGroupID: base.LockGroupID, Paths: []string{"docs/b.txt"},
	}, apiMeta())
	if model.Code(err) != "lock_conflict" {
		t.Fatalf("non-partial append conflict code = %q, want lock_conflict", model.Code(err))
	}
	locks := groupLockMap(t, fx, repo.ID, base.LockGroupID)
	if len(locks) != 1 || locks["docs/a.txt"].ExpiresAt == nil || *locks["docs/a.txt"].ExpiresAt != baseExpiry {
		t.Fatalf("non-partial conflict mutated group: %+v", locks)
	}

	// Partial conflict adds available paths, reports conflicts, keeps one expiry.
	partial, err := fx.service.CheckoutAppend(ctx, owner, repo.ID, service.CheckoutAppendInput{
		LockGroupID: base.LockGroupID, Paths: []string{"docs/b.txt", "docs/c.txt"}, Partial: true,
	}, apiMeta())
	if err != nil {
		t.Fatalf("partial append: %v", err)
	}
	if !partial.Partial || len(partial.Conflicts) != 1 || partial.Conflicts[0].Path != "docs/b.txt" ||
		partial.LockExpiresAt == nil || *partial.LockExpiresAt != baseExpiry {
		t.Fatalf("unexpected partial append response: %+v", partial)
	}
	locks = groupLockMap(t, fx, repo.ID, base.LockGroupID)
	if len(locks) != 2 {
		t.Fatalf("partial append locks = %+v, want docs/a and docs/c", locks)
	}
	for path, lock := range locks {
		if lock.ExpiresAt == nil || *lock.ExpiresAt != baseExpiry {
			t.Fatalf("group lock %s expiry=%v want %s", path, lock.ExpiresAt, baseExpiry)
		}
	}

	// Foreign actor and read-only actor are rejected without changes.
	if _, err := fx.service.CheckoutAppend(ctx, alice, repo.ID, service.CheckoutAppendInput{
		LockGroupID: base.LockGroupID, Paths: []string{"docs/d.txt"},
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("foreign append code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.CheckoutAppend(ctx, bob, repo.ID, service.CheckoutAppendInput{
		LockGroupID: base.LockGroupID, Paths: []string{"docs/d.txt"},
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("read-only append code = %q, want forbidden", model.Code(err))
	}
	if len(groupLockMap(t, fx, repo.ID, base.LockGroupID)) != 2 {
		t.Fatal("forbidden append changed group")
	}
	mustRelease(t, fx, alice, repo.ID, aliceLock.LockGroupID)

	// Expired group rejected and never revived; recovery then removes rows.
	if _, err := fx.db.ExecContext(ctx,
		`UPDATE file_locks SET expires_at = ? WHERE repo_id = ? AND lock_group_id = ?`,
		time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano), repo.ID, base.LockGroupID,
	); err != nil {
		t.Fatalf("expire base group: %v", err)
	}
	if _, err := fx.service.CheckoutAppend(ctx, owner, repo.ID, service.CheckoutAppendInput{
		LockGroupID: base.LockGroupID, Paths: []string{"docs/expired-add.txt"},
	}, apiMeta()); model.Code(err) != "not_found" {
		t.Fatalf("expired append code = %q, want not_found", model.Code(err))
	}
	expiredLocks := groupLockMap(t, fx, repo.ID, base.LockGroupID)
	if len(expiredLocks) != 2 {
		t.Fatalf("expired append revived/mutated group: %+v", expiredLocks)
	}
	if _, exists := expiredLocks["docs/expired-add.txt"]; exists {
		t.Fatal("expired append added new lock")
	}
	recovery, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC().Add(time.Hour), IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
	})
	if err != nil || recovery.ExpiredLocks == 0 {
		t.Fatalf("recovery expiry = %+v err=%v", recovery, err)
	}
	if _, err := fx.service.CheckoutAppend(ctx, owner, repo.ID, service.CheckoutAppendInput{
		LockGroupID: base.LockGroupID, Paths: []string{"docs/expired-add.txt"},
	}, apiMeta()); model.Code(err) != "not_found" {
		t.Fatalf("post-recovery expired append code = %q, want not_found", model.Code(err))
	}

	// Released group is rejected.
	released, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Paths: []string{"docs/released.txt"}}, apiMeta())
	if err != nil {
		t.Fatalf("released base checkout: %v", err)
	}
	mustRelease(t, fx, owner, repo.ID, released.LockGroupID)
	if _, err := fx.service.CheckoutAppend(ctx, owner, repo.ID, service.CheckoutAppendInput{
		LockGroupID: released.LockGroupID, Paths: []string{"docs/after-release.txt"},
	}, apiMeta()); model.Code(err) != "not_found" {
		t.Fatalf("released append code = %q, want not_found", model.Code(err))
	}
}

func TestCheckoutAppendMechanicalArchiveAndReadOnlyRules(t *testing.T) {
	fx, owner, alice, bob, _, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	base, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
	if err != nil {
		t.Fatalf("mechanical checkout: %v", err)
	}
	appended, err := fx.service.CheckoutAppend(ctx, alice, repo.ID, service.CheckoutAppendInput{
		LockGroupID: base.LockGroupID, Paths: []string{"docs/new-by-mechanical.txt"},
	}, apiMeta())
	if err != nil || appended.LockExpiresAt == nil {
		t.Fatalf("mechanical append = %+v err=%v", appended, err)
	}
	if _, exists := groupLockMap(t, fx, repo.ID, base.LockGroupID)["docs/new-by-mechanical.txt"]; !exists {
		t.Fatal("new path was not added to group")
	}
	if _, err := fx.service.CheckoutAppend(ctx, bob, repo.ID, service.CheckoutAppendInput{
		LockGroupID: base.LockGroupID, Paths: []string{"docs/readonly.txt"},
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("read-only append code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ArchiveRepository(ctx, owner, "work", "part-x", apiMeta()); err != nil {
		t.Fatalf("ArchiveRepository: %v", err)
	}
	if _, err := fx.service.CheckoutAppend(ctx, alice, repo.ID, service.CheckoutAppendInput{
		LockGroupID: base.LockGroupID, Paths: []string{"docs/archived.txt"},
	}, apiMeta()); model.Code(err) != "repository_archived" {
		t.Fatalf("archived append code = %q, want repository_archived", model.Code(err))
	}

	// Read-only lifecycle state rejects append as well.
	fx2, owner2, alice2, _, _, _, _, repo2, _ := prFixture(t)
	ctx2 := context.Background()
	setRepositoryWorkflowStatus(t, fx2, owner2, repo2.ID, "in-review")
	readonlyBase, err := fx2.service.Checkout(ctx2, alice2, repo2.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
	if err != nil {
		t.Fatalf("readonly base checkout: %v", err)
	}
	if _, err := fx2.db.ExecContext(ctx2,
		`UPDATE repo_metadata_values SET value_json = ? WHERE repo_id = ? AND field_key = 'status'`,
		`"done"`, repo2.ID,
	); err != nil {
		t.Fatalf("set repo done: %v", err)
	}
	if _, err := fx2.service.CheckoutAppend(ctx2, alice2, repo2.ID, service.CheckoutAppendInput{
		LockGroupID: readonlyBase.LockGroupID, Paths: []string{"docs/readonly-blocked.txt"},
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("read-only repo append code = %q, want forbidden", model.Code(err))
	}
}

func TestCheckoutAppendConcurrentReleaseExpiryAndCheckin(t *testing.T) {
	t.Run("append and release leave no half state", func(t *testing.T) {
		for iteration := 0; iteration < 5; iteration++ {
			fx, owner, _, _, _, _, _, repo, _ := prFixture(t)
			ctx := context.Background()
			base, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
			if err != nil {
				t.Fatalf("base checkout: %v", err)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			var appendErr, releaseErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, appendErr = fx.service.CheckoutAppend(ctx, owner, repo.ID, service.CheckoutAppendInput{
					LockGroupID: base.LockGroupID, Paths: []string{"docs/race.txt"},
				}, apiMeta())
			}()
			go func() {
				defer wg.Done()
				<-start
				_, releaseErr = fx.service.ReleaseLockGroup(ctx, owner, repo.ID, base.LockGroupID, apiMeta())
			}()
			close(start)
			wg.Wait()
			if releaseErr != nil {
				t.Fatalf("iteration %d release error: %v", iteration, releaseErr)
			}
			if appendErr != nil && model.Code(appendErr) != "not_found" {
				t.Fatalf("iteration %d append error: %v", iteration, appendErr)
			}
			if count := countRepoFileLocks(t, fx, repo.ID); count != 0 {
				t.Fatalf("iteration %d left %d locks after concurrent release/append", iteration, count)
			}
		}
	})

	t.Run("append and expiry recovery leave no half state", func(t *testing.T) {
		for iteration := 0; iteration < 3; iteration++ {
			fx, owner, _, _, _, _, _, repo, _ := prFixture(t)
			ctx := context.Background()
			base, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
			if err != nil {
				t.Fatalf("base checkout: %v", err)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			var appendErr, recoveryErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, appendErr = fx.service.CheckoutAppend(ctx, owner, repo.ID, service.CheckoutAppendInput{
					LockGroupID: base.LockGroupID, Paths: []string{"docs/race-expire.txt"},
				}, apiMeta())
			}()
			go func() {
				defer wg.Done()
				<-start
				_, recoveryErr = fx.service.RunRecovery(ctx, service.RecoveryOptions{
					Now: time.Now().UTC().Add(72 * time.Hour), IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
				})
			}()
			close(start)
			wg.Wait()
			if recoveryErr != nil {
				t.Fatalf("iteration %d recovery error: %v", iteration, recoveryErr)
			}
			if appendErr != nil && model.Code(appendErr) != "not_found" {
				t.Fatalf("iteration %d append error: %v", iteration, appendErr)
			}
			if count := countRepoFileLocks(t, fx, repo.ID); count != 0 {
				t.Fatalf("iteration %d left %d locks after concurrent expiry/append", iteration, count)
			}
		}
	})

	t.Run("append and checkin serialize consistently", func(t *testing.T) {
		for iteration := 0; iteration < 3; iteration++ {
			fx, owner, alice, _, _, _, _, repo, mainCommit := prFixture(t)
			ctx := context.Background()
			if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "race-branch", StartPoint: "main"}, apiMeta()); err != nil {
				t.Fatalf("CreateBranch: %v", err)
			}
			base, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Branch: "race-branch", Paths: []string{"docs/a.txt"}}, apiMeta())
			if err != nil {
				t.Fatalf("base checkout: %v", err)
			}
			content := []byte("race new file\n")
			digest := uploadObject(t, fx, content)
			key := fmt.Sprintf("race-append-checkin-%d", iteration)
			start := make(chan struct{})
			var wg sync.WaitGroup
			var appendErr, checkinErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_, appendErr = fx.service.CheckoutAppend(ctx, alice, repo.ID, service.CheckoutAppendInput{
					LockGroupID: base.LockGroupID, Branch: "race-branch", Paths: []string{"docs/race-new.txt"},
				}, apiMeta())
			}()
			go func() {
				defer wg.Done()
				<-start
				_, checkinErr = fx.service.Checkin(ctx, alice, repo.ID, service.CheckinInput{
					Branch: "race-branch", BaseCommitSHA: mainCommit, IdempotencyKey: key,
					Changes: []model.CheckinChange{{Path: "docs/race-new.txt", Action: "add", SHA256: digest}},
				}, apiMeta())
			}()
			close(start)
			wg.Wait()
			if appendErr != nil && model.Code(appendErr) != "not_found" {
				t.Fatalf("iteration %d append error: %v", iteration, appendErr)
			}
			if checkinErr != nil && model.Code(checkinErr) != "lock_not_held" {
				t.Fatalf("iteration %d checkin error: %v", iteration, checkinErr)
			}
			locks := groupLockMap(t, fx, repo.ID, base.LockGroupID)
			if _, ok := locks["docs/race-new.txt"]; !ok {
				t.Fatal("append did not add docs/race-new.txt")
			}
			var groupExpiry *string
			for path, lock := range locks {
				if lock.ExpiresAt == nil {
					t.Fatalf("race group lock %s has nil expiry", path)
				}
				if groupExpiry == nil {
					value := *lock.ExpiresAt
					groupExpiry = &value
				} else if *lock.ExpiresAt != *groupExpiry {
					t.Fatalf("race group lock %s expiry=%s differs from %s", path, *lock.ExpiresAt, *groupExpiry)
				}
			}
			if checkinErr == nil {
				head, err := fx.service.GetBranch(ctx, alice, repo.ID, "race-branch")
				if err != nil || head.HeadCommitSHA == mainCommit {
					t.Fatalf("check-in succeeded but branch head did not advance: %+v err=%v", head, err)
				}
			}
			mustRelease(t, fx, alice, repo.ID, base.LockGroupID)
		}
	})
}
