package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
)

type lockListEntryHTTP struct {
	ID          int64   `json:"id"`
	LockGroupID string  `json:"lock_group_id"`
	Scope       string  `json:"scope"`
	Path        *string `json:"path"`
	Holder      struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	} `json:"holder"`
	CreatedAt string  `json:"created_at"`
	ExpiresAt *string `json:"expires_at"`
}

type lockListResponseHTTP struct {
	Locks []lockListEntryHTTP `json:"locks"`
}

type locksHTTPFixture struct {
	env      testEnv
	owner    model.User
	alice    model.User
	bob      model.User
	dave     model.User
	repoID   int64
	repoPath string
}

func newLocksHTTPFixture(t *testing.T) locksHTTPFixture {
	t.Helper()
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	owner, err := env.st.CreateUserWithRole(ctx, "owner", "owner@example.test", model.RoleManager)
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	alice, err := env.st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := env.st.CreateUser(ctx, "bob", "bob@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["owner-token"] = owner
	tokens["alice-token"] = alice
	tokens["bob-token"] = bob
	tokens["dave-token"] = dave

	rec := env.request(t, http.MethodPost, "/api/v1/projects", "owner-token", map[string]any{
		"slug": "work", "name": "Work",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/work/repos", "owner-token", map[string]any{"slug": "part-x"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	repo := decodeRepository(t, rec)
	for team, member := range map[string]model.User{"mechanical": alice, "product-team": bob} {
		rec = env.request(t, http.MethodPut, "/api/v1/projects/work/teams/"+team+"/members", "owner-token", map[string]any{
			"user_ids": []int64{member.ID},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("assign %s status=%d body=%s", team, rec.Code, rec.Body.String())
		}
	}
	return locksHTTPFixture{
		env: env, owner: owner, alice: alice, bob: bob, dave: dave,
		repoID: repo.ID, repoPath: "/api/v1/repos/" + strconv.FormatInt(repo.ID, 10),
	}
}

func (f locksHTTPFixture) checkout(t *testing.T, token string, body map[string]any) checkoutResponseHTTP {
	t.Helper()
	rec := f.env.request(t, http.MethodPost, f.repoPath+"/checkout", token, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	var result checkoutResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	return result
}

func (f locksHTTPFixture) listLocks(t *testing.T, token string) (*httptest.ResponseRecorder, lockListResponseHTTP) {
	t.Helper()
	rec := f.env.request(t, http.MethodGet, f.repoPath+"/locks", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list locks status=%d body=%s", rec.Code, rec.Body.String())
	}
	var result lockListResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode locks: %v body=%s", err, rec.Body.String())
	}
	return rec, result
}

func assertSafeLockListBody(t *testing.T, body string) {
	t.Helper()
	for _, forbidden := range []string{
		"@example.test", "email", "token", "password", "credential", "ownerId", "repoId",
	} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(forbidden)) {
			t.Fatalf("lock list leaked forbidden field %q: %s", forbidden, body)
		}
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatalf("decode raw lock list: %v", err)
	}
	locks, _ := raw["locks"].([]any)
	for _, item := range locks {
		entry, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("lock entry is not an object: %#v", item)
		}
		for key := range entry {
			switch key {
			case "id", "lock_group_id", "scope", "path", "holder", "created_at", "expires_at":
			default:
				t.Fatalf("unexpected lock field %q in %s", key, body)
			}
		}
		holder, ok := entry["holder"].(map[string]any)
		if !ok || len(holder) != 2 || holder["id"] == nil || holder["username"] == nil {
			t.Fatalf("unsafe holder object in %s", body)
		}
	}
}

func TestListLocksHTTPRequiresAuthAndReturnsEmptyList(t *testing.T) {
	fx := newLocksHTTPFixture(t)

	if rec := fx.env.request(t, http.MethodGet, fx.repoPath+"/locks", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := fx.env.request(t, http.MethodGet, fx.repoPath+"/locks", "unknown-token", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown token status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := fx.env.request(t, http.MethodGet, fx.repoPath+"/locks", "dave-token", nil)
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("forbidden reader status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec, list := fx.listLocks(t, "bob-token")
	if len(list.Locks) != 0 || strings.TrimSpace(rec.Body.String()) != `{"locks":[]}` {
		t.Fatalf("empty lock list body=%s decoded=%+v", rec.Body.String(), list)
	}
}

func TestListLocksHTTPReturnsActiveFileLocksDeterministicallyAndExcludesExpired(t *testing.T) {
	fx := newLocksHTTPFixture(t)
	ownerLock := fx.checkout(t, "owner-token", map[string]any{"paths": []string{"z.txt"}})
	aliceLock := fx.checkout(t, "alice-token", map[string]any{"paths": []string{"a.txt"}})

	now := time.Now().UTC()
	expired := now.Add(-time.Hour).Format(time.RFC3339Nano)
	created := now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
	for _, expiredLock := range []struct{ group, scope, path string }{
		{"expired-file-group", "file", "expired.txt"},
		{"expired-repo-group", "repo", "*"},
	} {
		if _, err := fx.env.db.ExecContext(context.Background(),
			`INSERT INTO file_locks (repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			fx.repoID, fx.owner.ID, expiredLock.group, expiredLock.scope, expiredLock.path, expired, created,
		); err != nil {
			t.Fatalf("seed expired lock %s: %v", expiredLock.path, err)
		}
	}

	rec, list := fx.listLocks(t, "bob-token")
	if len(list.Locks) != 2 {
		t.Fatalf("active lock count = %d, want 2: %s", len(list.Locks), rec.Body.String())
	}
	if list.Locks[0].Path == nil || *list.Locks[0].Path != "a.txt" ||
		list.Locks[1].Path == nil || *list.Locks[1].Path != "z.txt" {
		t.Fatalf("locks not ordered deterministically by path: %+v", list.Locks)
	}
	if list.Locks[0].Scope != "file" || list.Locks[1].Scope != "file" ||
		list.Locks[0].LockGroupID != aliceLock.LockGroupID ||
		list.Locks[1].LockGroupID != ownerLock.LockGroupID {
		t.Fatalf("unexpected file lock fields: %+v", list.Locks)
	}
	if list.Locks[0].Holder.ID != fx.alice.ID || list.Locks[0].Holder.Username != "alice" ||
		list.Locks[1].Holder.ID != fx.owner.ID || list.Locks[1].Holder.Username != "owner" {
		t.Fatalf("unexpected holders: %+v", list.Locks)
	}
	for _, entry := range list.Locks {
		if entry.ID <= 0 || entry.CreatedAt == "" || entry.ExpiresAt == nil || *entry.ExpiresAt == "" {
			t.Fatalf("missing active lock fields: %+v", entry)
		}
	}
	assertSafeLockListBody(t, rec.Body.String())
	if strings.Contains(rec.Body.String(), "expired.txt") || strings.Contains(rec.Body.String(), "expired-") {
		t.Fatalf("expired locks leaked into list: %s", rec.Body.String())
	}
	_, second := fx.listLocks(t, "bob-token")
	if second.Locks[0].ID != list.Locks[0].ID || second.Locks[1].ID != list.Locks[1].ID {
		t.Fatalf("repeat lock listing order changed: %+v vs %+v", list.Locks, second.Locks)
	}
}

func TestListLocksHTTPReturnsActiveRepoLock(t *testing.T) {
	fx := newLocksHTTPFixture(t)
	held := fx.checkout(t, "owner-token", map[string]any{"scope": "repo"})
	if held.LockScope != "repo" || held.LockGroupID == "" {
		t.Fatalf("unexpected repo checkout: %+v", held)
	}
	rec, list := fx.listLocks(t, "bob-token")
	if len(list.Locks) != 1 {
		t.Fatalf("active repo lock count = %d, want 1: %s", len(list.Locks), rec.Body.String())
	}
	entry := list.Locks[0]
	if entry.Scope != "repo" || entry.Path != nil || entry.LockGroupID != held.LockGroupID ||
		entry.Holder.ID != fx.owner.ID || entry.Holder.Username != "owner" ||
		entry.ID <= 0 || entry.CreatedAt == "" || entry.ExpiresAt == nil {
		t.Fatalf("unexpected repo lock entry: %+v", entry)
	}
	assertSafeLockListBody(t, rec.Body.String())
	if strings.Contains(rec.Body.String(), `"*"`) {
		t.Fatalf("repo lock leaked wildcard path: %s", rec.Body.String())
	}
	_, repeat := fx.listLocks(t, "bob-token")
	if len(repeat.Locks) != 1 || repeat.Locks[0].ID != entry.ID {
		t.Fatalf("repeat repo lock listing changed: %+v", repeat.Locks)
	}
}
