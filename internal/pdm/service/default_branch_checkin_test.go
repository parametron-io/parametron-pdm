package service_test

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func newDefaultBranchGuardRepo(t *testing.T) (fixture, model.User, model.Project, model.Repository) {
	t.Helper()
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "guardwork", "private")
	repo, err := fx.service.CreateRepository(context.Background(), owner, project.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	return fx, owner, project, repo
}

func checkinBranchFileWithLock(t *testing.T, fx fixture, actor model.User, repoID int64, branch, base, key, path string, content []byte) (service.CheckinResult, error, service.CheckoutResult) {
	t.Helper()
	ctx := context.Background()
	digest := uploadObject(t, fx, content)
	checkout, err := fx.service.Checkout(ctx, actor, repoID, service.CheckoutInput{Branch: branch, Paths: []string{path}}, apiMeta())
	if err != nil {
		return service.CheckinResult{}, err, service.CheckoutResult{}
	}
	result, err := fx.service.Checkin(ctx, actor, repoID, service.CheckinInput{
		Branch: branch, BaseCommitSHA: base, IdempotencyKey: key,
		Changes: []model.CheckinChange{{Path: path, Action: string(model.ActionAdd), SHA256: digest}},
	}, apiMeta())
	return result, err, checkout
}

func checkinBranchFile(t *testing.T, fx fixture, actor model.User, repoID int64, branch, base, key, path string, content []byte) (service.CheckinResult, error) {
	t.Helper()
	result, err, checkout := checkinBranchFileWithLock(t, fx, actor, repoID, branch, base, key, path, content)
	if checkout.LockGroupID != "" {
		mustRelease(t, fx, actor, repoID, checkout.LockGroupID)
	}
	return result, err
}

func checkinMainFile(t *testing.T, fx fixture, actor model.User, repoID int64, base, key, path string, content []byte) (service.CheckinResult, error) {
	t.Helper()
	return checkinBranchFile(t, fx, actor, repoID, "", base, key, path, content)
}

func TestDefaultBranchCheckinGuardAllowsAndBlocks(t *testing.T) {
	t.Run("empty repo first checkin and non-default branches allowed", func(t *testing.T) {
		fx, owner, _, repo := newDefaultBranchGuardRepo(t)
		ctx := context.Background()
		first, err := checkinMainFile(t, fx, owner, repo.ID, "", "guard-first", "docs/a.txt", []byte("a\n"))
		if err != nil || len(first.CommitSHA) != 40 {
			t.Fatalf("initial default-branch checkin should be allowed: result=%+v err=%v", first, err)
		}
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
			t.Fatalf("CreateBranch: %v", err)
		}
		branchResult, err := checkinBranchFile(t, fx, owner, repo.ID, "feature", first.CommitSHA, "guard-branch", "docs/b.txt", []byte("b\n"))
		if err != nil {
			t.Fatalf("non-default branch checkin should be allowed: %v", err)
		}
		if branchResult.BaseCommitSHA != first.CommitSHA || branchResult.CommitSHA == first.CommitSHA {
			t.Fatalf("unexpected feature branch checkin: %+v", branchResult)
		}
	})

	t.Run("needed zero allows direct default branch", func(t *testing.T) {
		fx, owner, project, repo := newDefaultBranchGuardRepo(t)
		setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
			return strings.Replace(wf, "  needed: 1\n", "  needed: 0\n", 1)
		}, "guard-needed-zero")
		first, err := checkinMainFile(t, fx, owner, repo.ID, "", "guard-zero-1", "docs/a.txt", []byte("a\n"))
		if err != nil {
			t.Fatalf("needed-zero first checkin: %v", err)
		}
		second, err := checkinMainFile(t, fx, owner, repo.ID, first.CommitSHA, "guard-zero-2", "docs/b.txt", []byte("b\n"))
		if err != nil || second.BaseCommitSHA != first.CommitSHA {
			t.Fatalf("needed-zero direct default checkin should succeed: result=%+v err=%v", second, err)
		}
	})

	for _, needed := range []int{2, 3} {
		t.Run("needed_"+string(rune('0'+needed))+" blocks direct default branch", func(t *testing.T) {
			fx, owner, project, repo := newDefaultBranchGuardRepo(t)
			setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
				return strings.Replace(wf, "  needed: 1\n", "  needed: "+string(rune('0'+needed))+"\n", 1)
			}, "guard-needed-"+string(rune('0'+needed)))
			first, err := checkinMainFile(t, fx, owner, repo.ID, "", "guard-n-first", "docs/a.txt", []byte("a\n"))
			if err != nil {
				t.Fatalf("first checkin: %v", err)
			}
			_, err = checkinMainFile(t, fx, owner, repo.ID, first.CommitSHA, "guard-n-second", "docs/b.txt", []byte("b\n"))
			if model.Code(err) != "default_branch_checkin_blocked" {
				t.Fatalf("needed=%d direct default code = %q, want default_branch_checkin_blocked (err=%v)", needed, model.Code(err), err)
			}
			var domainErr *model.Error
			if !errorsAs(err, &domainErr) || domainErr.Details["needed"] != needed || domainErr.Details["branch"] != "main" || domainErr.Details["defaultBranch"] != "main" {
				t.Fatalf("needed=%d details = %+v", needed, domainErr)
			}
		})
	}

	t.Run("rejected checkin leaves no commit intent audit or lock mutation", func(t *testing.T) {
		fx, owner, _, repo := newDefaultBranchGuardRepo(t)
		ctx := context.Background()
		first, err := checkinMainFile(t, fx, owner, repo.ID, "", "guard-reject-first", "docs/a.txt", []byte("a\n"))
		if err != nil {
			t.Fatalf("first checkin: %v", err)
		}
		var auditBefore int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.checkin'`).Scan(&auditBefore); err != nil {
			t.Fatalf("audit before: %v", err)
		}
		digest := uploadObject(t, fx, []byte("b\n"))
		checkout := mustCheckoutBranch(t, fx, owner, repo.ID, "main", "docs/b.txt")
		lockSnapshot := func() string {
			rows, queryErr := fx.db.QueryContext(ctx, `SELECT path, owner_id, COALESCE(expires_at, '') FROM file_locks WHERE repo_id = ? AND lock_group_id = ? ORDER BY path`, repo.ID, checkout.LockGroupID)
			if queryErr != nil {
				t.Fatalf("query locks: %v", queryErr)
			}
			defer rows.Close()
			var snapshot strings.Builder
			for rows.Next() {
				var path, expires string
				var ownerID int64
				if scanErr := rows.Scan(&path, &ownerID, &expires); scanErr != nil {
					t.Fatalf("scan lock: %v", scanErr)
				}
				snapshot.WriteString(path + ":" + strconv.FormatInt(ownerID, 10) + ":" + expires + ";")
			}
			return snapshot.String()
		}
		locksBefore := lockSnapshot()
		_, err = fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
			BaseCommitSHA: first.CommitSHA, IdempotencyKey: "guard-reject-second",
			Changes: []model.CheckinChange{{Path: "docs/b.txt", Action: "add", SHA256: digest}},
		}, apiMeta())
		if model.Code(err) != "default_branch_checkin_blocked" {
			t.Fatalf("blocked code = %q (err=%v)", model.Code(err), err)
		}
		if locksAfter := lockSnapshot(); locksAfter != locksBefore {
			t.Fatalf("blocked checkin mutated locks: before=%q after=%q", locksBefore, locksAfter)
		}
		mustRelease(t, fx, owner, repo.ID, checkout.LockGroupID)
		head, err := fx.service.GetBranch(ctx, owner, repo.ID, "main")
		if err != nil || head.HeadCommitSHA != first.CommitSHA {
			t.Fatalf("main head changed after rejection: %+v err=%v", head, err)
		}
		var intentCount, auditAfter int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE repo_id = ? AND idempotency_key = 'guard-reject-second'`, repo.ID).Scan(&intentCount); err != nil || intentCount != 0 {
			t.Fatalf("blocked checkin created %d intents err=%v, want 0", intentCount, err)
		}
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.checkin'`).Scan(&auditAfter); err != nil || auditAfter != auditBefore {
			t.Fatalf("blocked checkin audit count = %d, want %d (err=%v)", auditAfter, auditBefore, err)
		}
	})
}

func TestDefaultBranchCheckinGuardLegacyFallbackAndCorruptPolicy(t *testing.T) {
	t.Run("missing approval section defaults to needed one", func(t *testing.T) {
		fx, owner, project, repo := newDefaultBranchGuardRepo(t)
		setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
			return strings.Replace(wf, "approval:\n  team: managers\n  needed: 1\n  ask_again: true\n", "", 1)
		}, "guard-fallback")
		first, err := checkinMainFile(t, fx, owner, repo.ID, "", "guard-fallback-first", "docs/a.txt", []byte("a\n"))
		if err != nil {
			t.Fatalf("first checkin: %v", err)
		}
		_, err = checkinMainFile(t, fx, owner, repo.ID, first.CommitSHA, "guard-fallback-second", "docs/b.txt", []byte("b\n"))
		if model.Code(err) != "default_branch_checkin_blocked" {
			t.Fatalf("fallback direct default code = %q, want default_branch_checkin_blocked (err=%v)", model.Code(err), err)
		}
		var domainErr *model.Error
		if !errorsAs(err, &domainErr) || domainErr.Details["needed"] != 1 || domainErr.Details["defaulted"] != true || domainErr.Details["reason"] != "approval_policy_defaulted" {
			t.Fatalf("fallback details = %+v", domainErr)
		}
	})

	t.Run("unreadable policy errors without allowing checkin", func(t *testing.T) {
		fx, owner, project, repo := newDefaultBranchGuardRepo(t)
		ctx := context.Background()
		first, err := checkinMainFile(t, fx, owner, repo.ID, "", "guard-corrupt-first", "docs/a.txt", []byte("a\n"))
		if err != nil {
			t.Fatalf("first checkin: %v", err)
		}
		digest := uploadObject(t, fx, []byte("b\n"))
		_ = mustCheckoutBranch(t, fx, owner, repo.ID, "main", "docs/b.txt")
		if _, err := fx.db.ExecContext(ctx, `UPDATE compiled_policies SET policy_blob_json = '{bad' WHERE project_id = ?`, project.ID); err != nil {
			t.Fatalf("corrupt compiled policy: %v", err)
		}
		_, err = fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
			BaseCommitSHA: first.CommitSHA, IdempotencyKey: "guard-corrupt-second",
			Changes: []model.CheckinChange{{Path: "docs/b.txt", Action: "add", SHA256: digest}},
		}, apiMeta())
		if err == nil {
			t.Fatal("unreadable policy checkin must fail")
		}
		headSHA, exists, headErr := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "main")
		if headErr != nil || !exists || headSHA != first.CommitSHA {
			t.Fatalf("ref changed after unreadable-policy rejection: head=%q exists=%v err=%v", headSHA, exists, headErr)
		}
		var intentCount int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE repo_id = ? AND idempotency_key = 'guard-corrupt-second'`, repo.ID).Scan(&intentCount); err != nil || intentCount != 0 {
			t.Fatalf("unreadable policy checkin created %d intents err=%v", intentCount, err)
		}
	})
}

func TestDefaultBranchCheckinGuardIdempotentReplayAndFirstCheckinRace(t *testing.T) {
	t.Run("completed checkin replay returns same result after policy tightens", func(t *testing.T) {
		fx, owner, project, repo := newDefaultBranchGuardRepo(t)
		setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
			return strings.Replace(wf, "  needed: 1\n", "  needed: 0\n", 1)
		}, "guard-replay-zero")
		digestA := uploadObject(t, fx, []byte("a\n"))
		ctx := context.Background()
		if digestA == "" {
			t.Fatal("empty digestA")
		}
		first, err := checkinMainFile(t, fx, owner, repo.ID, "", "guard-replay-a", "docs/a.txt", []byte("a\n"))
		if err != nil {
			t.Fatalf("first checkin: %v", err)
		}
		second, err := checkinMainFile(t, fx, owner, repo.ID, first.CommitSHA, "guard-replay-b", "docs/b.txt", []byte("b\n"))
		if err != nil {
			t.Fatalf("second checkin: %v", err)
		}
		// Restore default workflow file (needed:1) through config update, then
		// replay the previously completed key.
		defaultFiles, err := policypkg.DefaultTemplateFiles()
		if err != nil {
			t.Fatalf("DefaultTemplateFiles: %v", err)
		}
		updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", defaultFiles["workflows/repo-lifecycle.yaml"], "guard-replay-restore")
		replay, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
			BaseCommitSHA: "", IdempotencyKey: "guard-replay-a",
			Changes: []model.CheckinChange{{Path: "docs/a.txt", Action: "add", SHA256: digestA}},
		}, apiMeta())
		if err != nil || replay.CommitSHA != first.CommitSHA {
			t.Fatalf("completed checkin replay = %+v err=%v, want same commit %s", replay, err, first.CommitSHA)
		}
		head, err := fx.service.GetBranch(ctx, owner, repo.ID, "main")
		if err != nil || head.HeadCommitSHA != second.CommitSHA {
			t.Fatalf("replay changed main head: %+v err=%v", head, err)
		}
	})

	t.Run("two concurrent first checkins allow exactly one", func(t *testing.T) {
		fx, owner, _, repo := newDefaultBranchGuardRepo(t)
		ctx := context.Background()
		contentA, contentB := []byte("race-a\n"), []byte("race-b\n")
		digestA := uploadObject(t, fx, contentA)
		digestB := uploadObject(t, fx, contentB)
		checkoutA := mustCheckoutBranch(t, fx, owner, repo.ID, "main", "docs/race-a.txt")
		checkoutB := mustCheckoutBranch(t, fx, owner, repo.ID, "main", "docs/race-b.txt")
		type outcome struct {
			key    string
			result service.CheckinResult
			err    error
		}
		start := make(chan struct{})
		results := make(chan outcome, 2)
		var wg sync.WaitGroup
		for _, item := range []struct {
			key, path, digest string
		}{
			{"guard-race-a", "docs/race-a.txt", digestA},
			{"guard-race-b", "docs/race-b.txt", digestB},
		} {
			item := item
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				result, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
					BaseCommitSHA: "", IdempotencyKey: item.key,
					Changes: []model.CheckinChange{{Path: item.path, Action: "add", SHA256: item.digest}},
				}, apiMeta())
				results <- outcome{key: item.key, result: result, err: err}
			}()
		}
		close(start)
		wg.Wait()
		close(results)
		mustRelease(t, fx, owner, repo.ID, checkoutA.LockGroupID)
		mustRelease(t, fx, owner, repo.ID, checkoutB.LockGroupID)
		successes := 0
		blocked := 0
		var winner outcome
		for res := range results {
			if res.err == nil {
				successes++
				winner = res
				continue
			}
			if model.Code(res.err) == "default_branch_checkin_blocked" {
				blocked++
			} else {
				t.Fatalf("unexpected concurrent checkin error: %v", res.err)
			}
		}
		if successes != 1 || blocked != 1 {
			t.Fatalf("concurrent first checkins successes=%d blocked=%d, want 1 and 1", successes, blocked)
		}
		head, err := fx.service.GetBranch(ctx, owner, repo.ID, "main")
		if err != nil || head.HeadCommitSHA != winner.result.CommitSHA {
			t.Fatalf("main head = %+v, want winner %s (err=%v)", head, winner.result.CommitSHA, err)
		}
		var committed, total int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE repo_id = ? AND status = 'committed'`, repo.ID).Scan(&committed); err != nil {
			t.Fatalf("count committed intents: %v", err)
		}
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE repo_id = ?`, repo.ID).Scan(&total); err != nil {
			t.Fatalf("count total intents: %v", err)
		}
		if committed != 1 || total != 1 {
			t.Fatalf("concurrent first checkins intents committed=%d total=%d, want 1/1", committed, total)
		}
	})
}
