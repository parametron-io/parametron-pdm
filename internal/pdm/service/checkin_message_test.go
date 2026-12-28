package service_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func legacyCheckinRequestHash(t *testing.T, repoID int64, branch, baseCommitSHA string, changes []model.CheckinChange) string {
	t.Helper()
	payload := struct {
		RepoID        int64                 `json:"repo_id"`
		Branch        string                `json:"branch"`
		BaseCommitSHA string                `json:"base_commit_sha"`
		Changes       []model.CheckinChange `json:"changes"`
	}{
		RepoID: repoID, Branch: branch, BaseCommitSHA: baseCommitSHA, Changes: changes,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal legacy hash payload: %v", err)
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func lastMessageLine(message string) string {
	lines := strings.Split(strings.TrimRight(message, "\n"), "\n")
	return lines[len(lines)-1]
}

func TestCheckinMessageOptionalLegacyAndCustom(t *testing.T) {
	fx, owner, _, _, _, _, _, repo, mainCommit := prFixture(t)
	ctx := context.Background()
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	requireTrailer := func(commitSHA, key string) model.RepoCommit {
		t.Helper()
		commit, err := fx.service.GetRepositoryCommit(ctx, owner, repo.ID, commitSHA)
		if err != nil {
			t.Fatalf("GetRepositoryCommit: %v", err)
		}
		if lastMessageLine(commit.Message) != "Parametron-Intent: "+key {
			t.Fatalf("commit message does not end with intent trailer: %q", commit.Message)
		}
		return commit
	}

	// Omitted, empty, and whitespace-only messages keep the exact legacy hash
	// and generated commit message.
	legacyCases := []struct {
		key     string
		path    string
		message string
	}{
		{"msg-omitted", "docs/msg-omitted.txt", ""},
		{"msg-empty", "docs/msg-empty.txt", "   \t\n  "},
	}
	for _, tc := range legacyCases {
		content := []byte(tc.key + "\n")
		digest := uploadObject(t, fx, content)
		_ = mustCheckoutBranch(t, fx, owner, repo.ID, "main", tc.path)
		changes := []model.CheckinChange{{Path: tc.path, Action: "add", SHA256: digest}}
		result, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
			BaseCommitSHA: mainCommit, IdempotencyKey: tc.key, Message: tc.message, Changes: changes,
		}, apiMeta())
		if err != nil {
			t.Fatalf("legacy message checkin %s: %v", tc.key, err)
		}
		wantHash := legacyCheckinRequestHash(t, repo.ID, "main", mainCommit, changes)
		if result.RequestHash != wantHash {
			t.Fatalf("%s request hash = %q, want legacy %q", tc.key, result.RequestHash, wantHash)
		}
		commit := requireTrailer(result.CommitSHA, tc.key)
		wantMessage := "checkin: " + tc.key + "\n\nParametron-Intent: " + tc.key
		if commit.Message != wantMessage {
			t.Fatalf("%s commit message = %q, want legacy %q", tc.key, commit.Message, wantMessage)
		}
	}

	// Supplied message (Turkish + CRLF) is normalized, included in request hash,
	// appears in commit history, and is idempotent/conflict-checked.
	content := []byte("custom message content\n")
	digest := uploadObject(t, fx, content)
	_ = mustCheckoutBranch(t, fx, owner, repo.ID, "main", "docs/msg-custom.txt")
	changes := []model.CheckinChange{{Path: "docs/msg-custom.txt", Action: "add", SHA256: digest}}
	customRaw := "Türkçe açıklama: parça eklendi\r\nİkinci satır"
	customNormalized := "Türkçe açıklama: parça eklendi\nİkinci satır"
	result, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		BaseCommitSHA: mainCommit, IdempotencyKey: "msg-custom", Message: customRaw, Changes: changes,
	}, apiMeta())
	if err != nil {
		t.Fatalf("custom message checkin: %v", err)
	}
	legacyHash := legacyCheckinRequestHash(t, repo.ID, "main", mainCommit, changes)
	if result.RequestHash == legacyHash {
		t.Fatal("custom message did not change request hash")
	}
	commit := requireTrailer(result.CommitSHA, "msg-custom")
	wantMessage := customNormalized + "\n\nParametron-Intent: msg-custom"
	if commit.Message != wantMessage {
		t.Fatalf("custom commit message = %q, want %q", commit.Message, wantMessage)
	}
	history, err := fx.service.ListRepositoryCommits(ctx, owner, repo.ID, "main", "", 5, 0)
	if err != nil || len(history.Commits) == 0 || !strings.Contains(history.Commits[0].Message, customNormalized) {
		t.Fatalf("commit history missing custom message: %+v err=%v", history, err)
	}
	retry, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		BaseCommitSHA: mainCommit, IdempotencyKey: "msg-custom", Message: customRaw, Changes: changes,
	}, apiMeta())
	if err != nil || retry.CommitSHA != result.CommitSHA || retry.RequestHash != result.RequestHash {
		t.Fatalf("same message retry = %+v err=%v, want %+v", retry, err, result)
	}
	if _, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		BaseCommitSHA: mainCommit, IdempotencyKey: "msg-custom", Message: "farklı mesaj", Changes: changes,
	}, apiMeta()); model.Code(err) != "request_hash_mismatch" {
		t.Fatalf("different message same key code = %q, want request_hash_mismatch", model.Code(err))
	}
	if _, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		BaseCommitSHA: mainCommit, IdempotencyKey: "msg-custom", Changes: changes,
	}, apiMeta()); model.Code(err) != "request_hash_mismatch" {
		t.Fatalf("missing message same key code = %q, want request_hash_mismatch", model.Code(err))
	}

	// Boundary: 4096 runes accepted; Turkish characters preserved.
	maxMessage := strings.Repeat("a", 4096)
	maxContent := []byte("max message content\n")
	maxDigest := uploadObject(t, fx, maxContent)
	_ = mustCheckoutBranch(t, fx, owner, repo.ID, "main", "docs/msg-max.txt")
	maxResult, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		BaseCommitSHA: mainCommit, IdempotencyKey: "msg-max",
		Message: maxMessage, Changes: []model.CheckinChange{{Path: "docs/msg-max.txt", Action: "add", SHA256: maxDigest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("max length message checkin: %v", err)
	}
	maxCommit := requireTrailer(maxResult.CommitSHA, "msg-max")
	if maxCommit.Message != maxMessage+"\n\nParametron-Intent: msg-max" {
		t.Fatalf("max message commit mismatch length=%d", len(maxCommit.Message))
	}
}

func TestInvalidCheckinMessageRejectedWithoutSideEffects(t *testing.T) {
	fx, owner, _, _, _, _, _, repo, mainCommit := prFixture(t)
	ctx := context.Background()
	digest := uploadObject(t, fx, []byte("invalid message payload\n"))
	lock := mustCheckoutBranch(t, fx, owner, repo.ID, "main", "docs/invalid-message.txt")
	headBefore := branchHead(t, fx, repo.ID, "main")
	locksBefore := groupLockMap(t, fx, repo.ID, lock.LockGroupID)
	var intentsBefore, quotaBefore int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE idempotency_key LIKE 'invalid-msg-%'`).Scan(&intentsBefore); err != nil {
		t.Fatalf("count intents: %v", err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_quota_reservations`).Scan(&quotaBefore); err != nil {
		t.Fatalf("count quota: %v", err)
	}
	changes := []model.CheckinChange{{Path: "docs/invalid-message.txt", Action: "add", SHA256: digest}}
	cases := []struct {
		name    string
		message string
	}{
		{"nul", "hello\x00world"},
		{"control", "hello\x01world"},
		{"tab", "hello\tworld"},
		{"del", "hello\x7fworld"},
		{"lone_cr", "hello\rworld"},
		{"invalid_utf8", string([]byte{'a', 0xff, 'b'})},
		{"too_long", strings.Repeat("a", 4097)},
		{"trailer", "Parametron-Intent: other-key"},
		{"trailer_leading_case", "body\n   parametron-intent: spoof"},
		{"trailer_embedded", "line1\nParametron-Intent: spoof\nline2"},
	}
	for i, tc := range cases {
		key := "invalid-msg-" + tc.name
		_, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
			BaseCommitSHA: mainCommit, IdempotencyKey: key, Message: tc.message, Changes: changes,
		}, apiMeta())
		if model.Code(err) != "invalid_message" {
			t.Fatalf("%s code = %q, want invalid_message (err=%v)", tc.name, model.Code(err), err)
		}
		locksAfter := groupLockMap(t, fx, repo.ID, lock.LockGroupID)
		if len(locksAfter) != len(locksBefore) {
			t.Fatalf("%s mutated lock count", tc.name)
		}
		for path, before := range locksBefore {
			after, ok := locksAfter[path]
			if !ok || (before.ExpiresAt == nil) != (after.ExpiresAt == nil) ||
				(before.ExpiresAt != nil && after.ExpiresAt != nil && *before.ExpiresAt != *after.ExpiresAt) {
				t.Fatalf("%s mutated lock expiry for %s", tc.name, path)
			}
		}
		_ = i
	}
	if branchHead(t, fx, repo.ID, "main") != headBefore {
		t.Fatal("invalid message moved branch head")
	}
	var intentsAfter, quotaAfter int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE idempotency_key LIKE 'invalid-msg-%'`).Scan(&intentsAfter); err != nil || intentsAfter != intentsBefore {
		t.Fatalf("invalid message created intents %d->%d err=%v", intentsBefore, intentsAfter, err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_quota_reservations`).Scan(&quotaAfter); err != nil || quotaAfter != quotaBefore {
		t.Fatalf("invalid message changed quota reservations %d->%d err=%v", quotaBefore, quotaAfter, err)
	}
	_ = mustRelease
	mustRelease(t, fx, owner, repo.ID, lock.LockGroupID)
}

func TestCheckinMessageRecoveryFindsIntentTrailer(t *testing.T) {
	fx, owner, _, _, _, _, _, repo, mainCommit := prFixture(t)
	ctx := context.Background()
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "recover-msg", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch recover-msg: %v", err)
	}
	content := []byte("recover with message\n")
	digest := uploadObject(t, fx, content)
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
	customMessage := "Mesajlı commit — Türkçe\nİkinci satır"
	commitSHA, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
		RepoDir: repoDir, Parent: mainCommit, IdempotencyKey: "msg-recover-intent",
		Message: customMessage, AuthorDate: time.Now().UTC(),
		Changes: []gitstore.CommitChange{{Path: "docs/recover-message.txt", Action: "add", Content: content, SHA256: digest}},
	})
	if err != nil {
		t.Fatalf("BuildCommit: %v", err)
	}
	if err := gitstore.UpdateRefCAS(ctx, repoDir, "recover-msg", commitSHA, mainCommit); err != nil {
		t.Fatalf("UpdateRefCAS: %v", err)
	}
	now := time.Now().UTC()
	if _, err := fx.store.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: owner.ID, LockGroupID: "msg-recover-lock", Branch: "recover-msg",
		Paths: []string{"docs/recover-message.txt"}, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	}); err != nil {
		t.Fatalf("AcquireFileLocks: %v", err)
	}
	changes := []model.CheckinChange{{Path: "docs/recover-message.txt", Action: "add", SHA256: digest}}
	changesJSON, _ := json.Marshal(changes)
	if err := fx.store.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "msg-recover-intent", RepoID: repo.ID, Branch: "recover-msg",
		RequestHash: "hash-msg-recover-intent", BaseCommitSHA: mainCommit,
		ChangesJSON: string(changesJSON), Changes: changes,
		ActorID: owner.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("CreateCheckinIntent: %v", err)
	}
	recovery, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC(), IntentStaleAfter: 0, OrphanGrace: time.Hour,
	})
	if err != nil || recovery.IntentsCommitted != 1 {
		t.Fatalf("RunRecovery = %+v err=%v", recovery, err)
	}
	intent, err := fx.store.GetCheckinIntent(ctx, "msg-recover-intent")
	if err != nil || intent.Status != "committed" || intent.CommitSHA != commitSHA {
		t.Fatalf("recovered intent = %+v err=%v", intent, err)
	}
	branch, err := fx.service.GetBranch(ctx, owner, repo.ID, "recover-msg")
	if err != nil || branch.HeadCommitSHA != commitSHA {
		t.Fatalf("recovered branch = %+v err=%v", branch, err)
	}
	commit, err := fx.service.GetRepositoryCommit(ctx, owner, repo.ID, commitSHA)
	if err != nil || commit.Message != customMessage+"\n\nParametron-Intent: msg-recover-intent" {
		t.Fatalf("recovered commit message = %q err=%v", commit.Message, err)
	}
	if lastMessageLine(commit.Message) != "Parametron-Intent: msg-recover-intent" {
		t.Fatalf("recovered commit trailer not last line: %q", commit.Message)
	}
}
