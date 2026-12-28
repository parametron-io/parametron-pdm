package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

type checkoutFullHTTP struct {
	RepoID        int64  `json:"repo_id"`
	Branch        string `json:"branch"`
	BaseCommitSHA string `json:"base_commit_sha"`
	LockScope     string `json:"lock_scope"`
	LockGroupID   string `json:"lock_group_id"`
	Files         []struct {
		Path        string `json:"path"`
		Locked      bool   `json:"locked"`
		Writable    bool   `json:"writable"`
		LockID      *int64 `json:"lock_id"`
		LockGroupID string `json:"lock_group_id"`
	} `json:"files"`
	Partial       bool                 `json:"partial"`
	Conflicts     []model.LockConflict `json:"conflicts"`
	ExcludedPaths []string             `json:"excluded_paths"`
}

func TestDependencyGraphCheckoutAppendAndLockPolicyAPIs(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	alice, err := env.st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	tokens["alice-token"] = alice
	repoID := createRepoForAPI(t, env)
	allowDirectDefaultBranchForAPI(t, env, "customer-a")
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/mechanical/members", env.token, map[string]any{
		"user_ids": []int64{alice.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign alice status = %d (body=%s)", rec.Code, rec.Body.String())
	}

	if rec := env.request(t, http.MethodGet, repoPath+"/dependency-graph", env.token, nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "dependency_graph_not_found" {
		t.Fatalf("missing graph status=%d body=%s", rec.Code, rec.Body.String())
	}

	var mainCommit string
	for i, item := range []struct{ path string }{
		{"assemblies/top.FCStd"}, {"parts/a.FCStd"}, {"parts/b.FCStd"}, {"library/bolt.FCStd"}, {"shared/x.FCStd"},
	} {
		mainCommit = seedHTTPMainCommit(t, env, repoID, item.path, "dep-seed-"+strconv.Itoa(i), []byte(item.path+"\n"))
	}

	edges := []model.DependencyEdge{
		{Path: "assemblies/top.FCStd", DependsOn: []string{"parts/b.FCStd", "parts/a.FCStd", "library/bolt.FCStd"}},
		{Path: "parts/a.FCStd", DependsOn: []string{"shared/x.FCStd", "library/bolt.FCStd"}},
		{Path: "parts/b.FCStd", DependsOn: []string{"assemblies/top.FCStd"}},
	}
	rec := env.request(t, http.MethodPut, repoPath+"/dependency-graph", env.token, map[string]any{
		"commit_sha": mainCommit, "source": "local_checkin", "edges": edges,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("put dependency graph status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var graph model.DependencyGraph
	if err := json.Unmarshal(rec.Body.Bytes(), &graph); err != nil {
		t.Fatalf("decode graph: %v", err)
	}
	if graph.RepoID != repoID || graph.CommitSHA != mainCommit || graph.Source != "local_checkin" || len(graph.Edges) != 3 ||
		graph.Edges[0].Path != "assemblies/top.FCStd" || len(graph.Edges[0].DependsOn) != 3 {
		t.Fatalf("unexpected graph: %+v", graph)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/dependency-graph", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("get dependency graph status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &graph); err != nil || graph.CommitSHA != mainCommit {
		t.Fatalf("get dependency graph = %+v err=%v", graph, err)
	}
	if rec = env.request(t, http.MethodPut, repoPath+"/dependency-graph", env.token, map[string]any{
		"commit_sha": mainCommit, "source": "local_checkin",
		"edges": []map[string]any{{"path": "../bad", "depends_on": []string{"a"}}},
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_dependency_graph" {
		t.Fatalf("invalid graph status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Dependency-scope checkout returns excluded paths and atomic locks.
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{
		"scope": "dependencies", "paths": []string{"assemblies/top.FCStd"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("dependency checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkout checkoutFullHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode dependency checkout: %v", err)
	}
	if checkout.LockScope != "dependencies" || checkout.LockGroupID == "" || checkout.Partial ||
		len(checkout.ExcludedPaths) != 1 || checkout.ExcludedPaths[0] != "library/bolt.FCStd" {
		t.Fatalf("unexpected dependency checkout: %+v", checkout)
	}
	lockedPaths := map[string]bool{}
	for _, file := range checkout.Files {
		lockedPaths[file.Path] = file.Locked && file.Writable && file.LockID != nil
	}
	for _, path := range []string{"assemblies/top.FCStd", "parts/a.FCStd", "parts/b.FCStd", "shared/x.FCStd"} {
		if !lockedPaths[path] {
			t.Fatalf("expected locked path %q in %+v", path, checkout.Files)
		}
	}
	if lockedPaths["library/bolt.FCStd"] {
		t.Fatalf("excluded library path must be read-only: %+v", checkout.Files)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+checkout.LockGroupID, env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("release dependency group status = %d", rec.Code)
	}

	// Partial dependency checkout reports conflicts deterministically.
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{"paths": []string{"parts/b.FCStd"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("seed partial lock status = %d", rec.Code)
	}
	var conflictLock checkoutFullHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &conflictLock); err != nil {
		t.Fatalf("decode conflict lock: %v", err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{
		"scope": "dependencies", "paths": []string{"assemblies/top.FCStd"}, "partial": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("partial checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var partial checkoutFullHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &partial); err != nil {
		t.Fatalf("decode partial checkout: %v", err)
	}
	if !partial.Partial || partial.LockGroupID == "" || len(partial.Conflicts) != 1 ||
		partial.Conflicts[0].Path != "parts/b.FCStd" || partial.Conflicts[0].OwnerID != env.user.ID ||
		partial.Conflicts[0].LockGroupID != conflictLock.LockGroupID {
		t.Fatalf("unexpected partial checkout: %+v", partial)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+partial.LockGroupID, env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("release partial group status = %d", rec.Code)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+conflictLock.LockGroupID, env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("release conflict lock status = %d", rec.Code)
	}

	// Server-resolved append extends the existing group.
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{
		"scope": "dependencies", "paths": []string{"parts/a.FCStd"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("append base status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var appendBase checkoutFullHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &appendBase); err != nil {
		t.Fatalf("decode append base: %v", err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkout/append", env.token, map[string]any{
		"lock_group_id": appendBase.LockGroupID, "paths": []string{"parts/b.FCStd"}, "branch": "main",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("append status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var appended checkoutFullHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &appended); err != nil {
		t.Fatalf("decode append: %v", err)
	}
	if appended.LockGroupID != appendBase.LockGroupID || appended.LockScope != "dependencies" {
		t.Fatalf("unexpected append response: %+v", appended)
	}
	appendedLocked := map[string]bool{}
	for _, file := range appended.Files {
		appendedLocked[file.Path] = file.Locked && file.Writable
	}
	if !appendedLocked["assemblies/top.FCStd"] || !appendedLocked["parts/b.FCStd"] || appendedLocked["library/bolt.FCStd"] {
		t.Fatalf("unexpected appended files: %+v", appended.Files)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+appendBase.LockGroupID, env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("release append group status = %d", rec.Code)
	}

	// Heartbeat, transfer, and force-unlock endpoints.
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{"paths": []string{"shared/x.FCStd"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("lock for heartbeat status = %d", rec.Code)
	}
	var heartbeatLock checkoutFullHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &heartbeatLock); err != nil {
		t.Fatalf("decode heartbeat lock: %v", err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/locks/heartbeat", env.token, map[string]any{"lock_group_id": heartbeatLock.LockGroupID})
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var heartbeatResult service.LockHeartbeatResult
	if err := json.Unmarshal(rec.Body.Bytes(), &heartbeatResult); err != nil {
		t.Fatalf("decode heartbeat result: %v", err)
	}
	if len(heartbeatResult.ExtendedPaths) != 1 || heartbeatResult.ExtendedPaths[0] != "shared/x.FCStd" || heartbeatResult.ExpiresAt == nil {
		t.Fatalf("unexpected heartbeat result: %+v", heartbeatResult)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/locks/heartbeat", "alice-token", map[string]any{"lock_group_id": heartbeatLock.LockGroupID}); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign heartbeat status = %d, want 403", rec.Code)
	}
	groupLocks, err := env.st.GetLockGroup(ctx, repoID, heartbeatLock.LockGroupID)
	if err != nil || len(groupLocks) != 1 {
		t.Fatalf("load heartbeat group: %+v err=%v", groupLocks, err)
	}
	lockID := groupLocks[0].ID
	rec = env.request(t, http.MethodPost, repoPath+"/locks/"+strconv.FormatInt(lockID, 10)+"/transfer", env.token, map[string]any{"user_id": alice.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("transfer status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var transferred model.FileLock
	if err := json.Unmarshal(rec.Body.Bytes(), &transferred); err != nil || transferred.ID != lockID || transferred.OwnerID != alice.ID {
		t.Fatalf("transferred lock = %+v err=%v", transferred, err)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/locks/heartbeat", "alice-token", map[string]any{"lock_group_id": heartbeatLock.LockGroupID}); rec.Code != http.StatusOK {
		t.Fatalf("new owner heartbeat status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/locks/"+strconv.FormatInt(lockID, 10)+"/transfer", "alice-token", map[string]any{"user_id": env.user.ID}); rec.Code != http.StatusForbidden {
		t.Fatalf("alice transfer status = %d, want 403", rec.Code)
	}
	// Instance admin can force-unlock a group owned by another actor with audit.
	rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+heartbeatLock.LockGroupID, env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin force unlock status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var forceCount int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.lock_force_unlocked' AND scope_id = ?`, repoID).Scan(&forceCount); err != nil || forceCount != 1 {
		t.Fatalf("force unlock audit count = %d err=%v, want 1", forceCount, err)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/locks/heartbeat", "alice-token", map[string]any{"lock_group_id": heartbeatLock.LockGroupID}); rec.Code != http.StatusNotFound {
		t.Fatalf("heartbeat after force unlock status = %d, want 404", rec.Code)
	}
}
