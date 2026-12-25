package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

func shaHex(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func createTestRepo(t *testing.T, st *store.Store, actor model.User, projectSlug, repoSlug string) model.Repository {
	t.Helper()
	repo, err := st.CreateRepository(context.Background(), store.CreateRepositoryParams{
		ProjectSlug:   projectSlug,
		Slug:          repoSlug,
		DefaultBranch: "main",
		Visibility:    model.VisibilityPrivate,
		ActorID:       actor.ID,
		Origin:        audit.OriginAPI,
	}, nil)
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	return repo
}

func TestAcquireLocksConflictIsAtomicAndRelease(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	other, err := st.EnsureBootstrapUser(ctx, "other", "other@parametron.local")
	if err != nil {
		t.Fatalf("second user: %v", err)
	}
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	repo := createTestRepo(t, st, user, "customer-a", "part-x")
	now := time.Now().UTC()

	locks, err := st.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID:      repo.ID,
		OwnerID:     user.ID,
		LockGroupID: "group-1",
		Paths:       []string{"b.txt", "a.txt"},
		Origin:      audit.OriginAPI,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("AcquireFileLocks: %v", err)
	}
	if len(locks) != 2 || locks[0].Path != "a.txt" || locks[1].Path != "b.txt" || locks[0].LockGroupID != "group-1" {
		t.Fatalf("unexpected locks: %+v", locks)
	}

	_, err = st.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID:      repo.ID,
		OwnerID:     other.ID,
		LockGroupID: "group-other",
		Paths:       []string{"c.txt", "a.txt"},
		Origin:      audit.OriginAPI,
		Now:         now,
	})
	if model.Code(err) != "lock_conflict" {
		t.Fatalf("conflict code = %q, want lock_conflict (err=%v)", model.Code(err), err)
	}
	var conflict *model.Error
	if !errorsAs(err, &conflict) || conflict.Details["path"] != "a.txt" || conflict.Details["ownerId"] != user.ID {
		t.Fatalf("conflict details = %+v", conflict)
	}

	// All-or-nothing: c.txt must remain free after the conflicting request.
	if _, err := st.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID:      repo.ID,
		OwnerID:     other.ID,
		LockGroupID: "group-free",
		Paths:       []string{"c.txt"},
		Origin:      audit.OriginAPI,
		Now:         now,
	}); err != nil {
		t.Fatalf("free path should be lockable after failed acquisition: %v", err)
	}

	if _, err := st.ReleaseLockGroup(ctx, store.ReleaseLockGroupParams{
		RepoID:      repo.ID,
		OwnerID:     other.ID,
		LockGroupID: "group-1",
		Origin:      audit.OriginAPI,
		Now:         now,
	}); model.Code(err) != "forbidden" {
		t.Fatalf("foreign release code = %q, want forbidden", model.Code(err))
	}

	released, err := st.ReleaseLockGroup(ctx, store.ReleaseLockGroupParams{
		RepoID:      repo.ID,
		OwnerID:     user.ID,
		LockGroupID: "group-1",
		Origin:      audit.OriginAPI,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("ReleaseLockGroup: %v", err)
	}
	if len(released) != 2 || released[0].Path != "a.txt" || released[1].Path != "b.txt" {
		t.Fatalf("released = %+v", released)
	}
	if _, err := st.ReleaseLockGroup(ctx, store.ReleaseLockGroupParams{
		RepoID:      repo.ID,
		OwnerID:     user.ID,
		LockGroupID: "group-1",
		Origin:      audit.OriginAPI,
		Now:         now,
	}); model.Code(err) != "not_found" {
		t.Fatalf("second release code = %q, want not_found", model.Code(err))
	}

	var acquiredAudits, releasedAudits int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.lock_acquired'`).Scan(&acquiredAudits); err != nil {
		t.Fatalf("count acquired audit: %v", err)
	}
	if acquiredAudits != 2 {
		t.Fatalf("lock_acquired audit count = %d, want 2", acquiredAudits)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.lock_released'`).Scan(&releasedAudits); err != nil {
		t.Fatalf("count released audit: %v", err)
	}
	if releasedAudits != 1 {
		t.Fatalf("lock_released audit count = %d, want 1", releasedAudits)
	}
}

func TestAcquireReclaimsExpiredLocksAndReleaseExpired(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	other, _ := st.EnsureBootstrapUser(ctx, "other", "other@parametron.local")
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	repo := createTestRepo(t, st, user, "customer-a", "part-x")
	now := time.Now().UTC()
	past := now.Add(-time.Minute)

	if _, err := st.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: user.ID, LockGroupID: "expired", Paths: []string{"a.txt"},
		ExpiresAt: &past, Origin: audit.OriginAPI, Now: past.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("acquire expiring lock: %v", err)
	}
	// second owner reclaims the expired path atomically
	locks, err := st.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: other.ID, LockGroupID: "reclaimed", Paths: []string{"a.txt"},
		Origin: audit.OriginAPI, Now: now,
	})
	if err != nil {
		t.Fatalf("reclaim expired lock: %v", err)
	}
	if locks[0].OwnerID != other.ID {
		t.Fatalf("unexpected lock owner: %+v", locks[0])
	}

	future := now.Add(time.Minute)
	if _, err := st.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: user.ID, LockGroupID: "future", Paths: []string{"b.txt"},
		ExpiresAt: &future, Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("acquire future lock: %v", err)
	}
	count, err := st.ReleaseExpiredLocks(ctx, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("ReleaseExpiredLocks: %v", err)
	}
	if count != 1 {
		t.Fatalf("released expired count = %d, want 1", count)
	}
	active, err := st.ActiveLocksForRepoOwner(ctx, repo.ID, other.ID, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("ActiveLocksForRepoOwner: %v", err)
	}
	if len(active) != 1 || active[0].Path != "a.txt" {
		t.Fatalf("unexpected remaining locks: %+v", active)
	}
}

func TestCheckinIntentLifecycleAndAppendOnlyAudit(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	repo := createTestRepo(t, st, user, "customer-a", "part-x")
	now := time.Now().UTC()
	digest := shaHex("content")
	changes := []model.CheckinChange{{Path: "src/a.txt", Action: "add", SHA256: digest}}

	err := st.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "intent-1", RepoID: repo.ID, RequestHash: "hash-1", BaseCommitSHA: "",
		ChangesJSON: `[{"path":"src/a.txt","action":"add","sha256":"` + digest + `"}]`,
		Changes:     changes, ActorID: user.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	})
	if model.Code(err) != "lock_not_held" {
		t.Fatalf("unlocked intent code = %q, want lock_not_held", model.Code(err))
	}

	if _, err := st.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: user.ID, LockGroupID: "group-1", Paths: []string{"src/a.txt"},
		Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("AcquireFileLocks: %v", err)
	}
	err = st.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "intent-1", RepoID: repo.ID, RequestHash: "hash-1", BaseCommitSHA: "",
		ChangesJSON: `[{"path":"src/a.txt","action":"add","sha256":"` + digest + `"}]`,
		Changes:     changes, ActorID: user.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	})
	if err != nil {
		t.Fatalf("CreateCheckinIntent: %v", err)
	}
	err = st.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "intent-1", RepoID: repo.ID, RequestHash: "hash-1", BaseCommitSHA: "",
		ChangesJSON: `[]`, Changes: changes, ActorID: user.ID, Origin: audit.OriginAPI, Now: now,
	})
	if model.Code(err) != "idempotency_conflict" {
		t.Fatalf("duplicate intent code = %q, want idempotency_conflict", model.Code(err))
	}

	intent, err := st.GetCheckinIntent(ctx, "intent-1")
	if err != nil {
		t.Fatalf("GetCheckinIntent: %v", err)
	}
	if intent.Status != "prepared" || intent.RepoID != repo.ID || intent.ActorID == nil || *intent.ActorID != user.ID || intent.Origin != "api" {
		t.Fatalf("unexpected intent: %+v", intent)
	}

	commitSHA := "1111111111111111111111111111111111111111"
	if err := st.FinalizeCheckin(ctx, store.FinalizeCheckinParams{
		IdempotencyKey: "intent-1", RepoID: repo.ID, CommitSHA: commitSHA, Branch: "main",
		Changes: changes, Objects: []store.CheckinObject{{SHA256: digest, SizeBytes: 7}},
		ActorID: user.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now.Add(time.Second),
	}); err != nil {
		t.Fatalf("FinalizeCheckin: %v", err)
	}

	committed, _ := st.GetCheckinIntent(ctx, "intent-1")
	if committed.Status != "committed" || committed.CommitSHA != commitSHA {
		t.Fatalf("finalized intent: %+v", committed)
	}
	var storageKey string
	if err := db.QueryRowContext(ctx, `SELECT storage_key FROM lfs_objects WHERE repo_id = ? AND sha256 = ?`, repo.ID, digest).Scan(&storageKey); err != nil {
		t.Fatalf("load lfs object: %v", err)
	}
	if storageKey != digest[:2]+"/"+digest {
		t.Fatalf("storage_key = %q", storageKey)
	}

	// Idempotent repeat with the same commit is a no-op; audit stays single.
	if err := st.FinalizeCheckin(ctx, store.FinalizeCheckinParams{
		IdempotencyKey: "intent-1", RepoID: repo.ID, CommitSHA: commitSHA, Branch: "main",
		Changes: changes, Objects: []store.CheckinObject{{SHA256: digest, SizeBytes: 7}},
		ActorID: user.ID, Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("idempotent FinalizeCheckin: %v", err)
	}
	var checkinAudits int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.checkin'`).Scan(&checkinAudits); err != nil {
		t.Fatalf("count checkin audits: %v", err)
	}
	if checkinAudits != 1 {
		t.Fatalf("repo.checkin audit count = %d, want 1", checkinAudits)
	}
	if err := st.FinalizeCheckin(ctx, store.FinalizeCheckinParams{
		IdempotencyKey: "intent-1", RepoID: repo.ID, CommitSHA: "2222222222222222222222222222222222222222",
		Branch: "main", Changes: changes, ActorID: user.ID, Origin: audit.OriginAPI, Now: now,
	}); model.Code(err) != "idempotency_conflict" {
		t.Fatalf("different commit finalize code = %q, want idempotency_conflict", model.Code(err))
	}
}

func TestPreparedIntentFailureAndReferencedObjects(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	repo := createTestRepo(t, st, user, "customer-a", "part-x")
	now := time.Now().UTC()
	preparedDigest := shaHex("pending")
	committedDigest := shaHex("committed")

	if _, err := st.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: user.ID, LockGroupID: "g1", Paths: []string{"pending.txt", "done.txt"},
		Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("AcquireFileLocks: %v", err)
	}
	if err := st.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "pending-intent", RepoID: repo.ID, RequestHash: "h1", BaseCommitSHA: "",
		ChangesJSON: `[{"path":"pending.txt","action":"add","sha256":"` + preparedDigest + `"}]`,
		Changes:     []model.CheckinChange{{Path: "pending.txt", Action: "add", SHA256: preparedDigest}},
		ActorID:     user.ID, Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("CreateCheckinIntent: %v", err)
	}

	referenced, err := st.ListReferencedObjectSHAs(ctx)
	if err != nil {
		t.Fatalf("ListReferencedObjectSHAs: %v", err)
	}
	if _, ok := referenced[preparedDigest]; !ok {
		t.Fatal("prepared intent object digest must be referenced")
	}

	prepared, err := st.ListPreparedIntents(ctx)
	if err != nil || len(prepared) != 1 || prepared[0].IdempotencyKey != "pending-intent" {
		t.Fatalf("ListPreparedIntents = %+v, %v", prepared, err)
	}
	if err := st.FailCheckinIntent(ctx, "pending-intent", now.Add(time.Second)); err != nil {
		t.Fatalf("FailCheckinIntent: %v", err)
	}
	if prepared, err := st.ListPreparedIntents(ctx); err != nil || len(prepared) != 0 {
		t.Fatalf("prepared intents after fail = %+v, %v", prepared, err)
	}
	if err := st.FailCheckinIntent(ctx, "pending-intent", now); model.Code(err) != "not_found" {
		t.Fatalf("second fail code = %q, want not_found", model.Code(err))
	}

	// Finalize another intent to create an lfs_objects reference.
	if err := st.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "done-intent", RepoID: repo.ID, RequestHash: "h2", BaseCommitSHA: "",
		ChangesJSON: `[{"path":"done.txt","action":"add","sha256":"` + committedDigest + `"}]`,
		Changes:     []model.CheckinChange{{Path: "done.txt", Action: "add", SHA256: committedDigest}},
		ActorID:     user.ID, Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("CreateCheckinIntent done: %v", err)
	}
	if err := st.FinalizeCheckin(ctx, store.FinalizeCheckinParams{
		IdempotencyKey: "done-intent", RepoID: repo.ID, CommitSHA: "3333333333333333333333333333333333333333",
		Branch: "main", Changes: []model.CheckinChange{{Path: "done.txt", Action: "add", SHA256: committedDigest}},
		Objects: []store.CheckinObject{{SHA256: committedDigest, SizeBytes: 9}},
		ActorID: user.ID, Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("FinalizeCheckin: %v", err)
	}
	referenced, err = st.ListReferencedObjectSHAs(ctx)
	if err != nil {
		t.Fatalf("ListReferencedObjectSHAs final: %v", err)
	}
	if _, ok := referenced[committedDigest]; !ok {
		t.Fatal("finalized object digest must be referenced")
	}
	if _, ok := referenced[preparedDigest]; ok {
		t.Fatal("failed intent object digest must no longer be referenced")
	}
}

func TestGetRepositoryByID(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	repo := createTestRepo(t, st, user, "customer-a", "part-x")

	loaded, err := st.GetRepositoryByID(ctx, repo.ID)
	if err != nil || loaded != repo {
		t.Fatalf("GetRepositoryByID = %+v, %v", loaded, err)
	}
	if _, err := st.GetRepositoryByID(ctx, 9999); model.Code(err) != "not_found" {
		t.Fatalf("missing repository code = %q, want not_found", model.Code(err))
	}
}

func errorsAs(err error, target **model.Error) bool {
	if domainErr, ok := err.(*model.Error); ok {
		*target = domainErr
		return true
	}
	return false
}
