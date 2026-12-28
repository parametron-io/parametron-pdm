package service_test

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func seedFilesBatch(t *testing.T, fx fixture, actor model.User, repoID int64, key string, files map[string][]byte) string {
	t.Helper()
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	checkout := mustCheckout(t, fx, actor, repoID, paths...)
	changes := make([]model.CheckinChange, 0, len(paths))
	for _, path := range paths {
		digest := uploadObject(t, fx, files[path])
		changes = append(changes, model.CheckinChange{Path: path, Action: string(model.ActionAdd), SHA256: digest})
	}
	result, err := fx.service.Checkin(context.Background(), actor, repoID, service.CheckinInput{
		BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: key, Changes: changes,
	}, apiMeta())
	if err != nil {
		t.Fatalf("seed batch checkin %s: %v", key, err)
	}
	mustRelease(t, fx, actor, repoID, checkout.LockGroupID)
	return result.CommitSHA
}

func testDependencyEdges() []model.DependencyEdge {
	return []model.DependencyEdge{
		{Path: "assemblies/top.FCStd", DependsOn: []string{"parts/b.FCStd", "parts/a.FCStd", "library/bolt.FCStd"}},
		{Path: "parts/a.FCStd", DependsOn: []string{"shared/x.FCStd", "library/bolt.FCStd"}},
		{Path: "parts/b.FCStd", DependsOn: []string{"assemblies/top.FCStd"}},
	}
}

func lockedCheckoutFile(t *testing.T, checkout service.CheckoutResult, path string) service.CheckoutFile {
	t.Helper()
	for _, file := range checkout.Files {
		if file.Path == path {
			return file
		}
	}
	t.Fatalf("checkout files missing %q: %+v", path, checkout.Files)
	return service.CheckoutFile{}
}

func TestDependencyGraphIngestionValidationAndLookup(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "work", "private")
	repo, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	_ = project
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	seedFilesBatch(t, fx, owner, repo.ID, "seed-graph-files", map[string][]byte{
		"assemblies/top.FCStd": []byte("top\n"),
		"parts/a.FCStd":        []byte("a\n"),
		"parts/b.FCStd":        []byte("b\n"),
		"library/bolt.FCStd":   []byte("bolt\n"),
	})
	head, err := fx.service.GetBranch(ctx, owner, repo.ID, "main")
	if err != nil {
		t.Fatalf("GetBranch main: %v", err)
	}

	graph, err := fx.service.IngestDependencyGraph(ctx, owner, repo.ID, service.DependencyGraphInput{
		CommitSHA: head.HeadCommitSHA, Source: "local_checkin", Edges: testDependencyEdges(),
	}, apiMeta())
	if err != nil {
		t.Fatalf("IngestDependencyGraph: %v", err)
	}
	if graph.CommitSHA != head.HeadCommitSHA || graph.Source != "local_checkin" || graph.RepoID != repo.ID || graph.UpdatedAt == "" {
		t.Fatalf("unexpected graph: %+v", graph)
	}
	if len(graph.Edges) != 3 {
		t.Fatalf("graph edges = %+v", graph.Edges)
	}
	if graph.Edges[0].Path != "assemblies/top.FCStd" || strings.Join(graph.Edges[0].DependsOn, ",") != "library/bolt.FCStd,parts/a.FCStd,parts/b.FCStd" {
		t.Fatalf("graph edges not canonical: %+v", graph.Edges)
	}
	if graph.Edges[1].Path != "parts/a.FCStd" || strings.Join(graph.Edges[1].DependsOn, ",") != "library/bolt.FCStd,shared/x.FCStd" {
		t.Fatalf("graph edge 1 not canonical: %+v", graph.Edges[1])
	}
	if graph.Edges[2].Path != "parts/b.FCStd" || strings.Join(graph.Edges[2].DependsOn, ",") != "assemblies/top.FCStd" {
		t.Fatalf("graph edge 2 not canonical: %+v", graph.Edges[2])
	}

	latest, err := fx.service.GetLatestDependencyGraph(ctx, owner, repo.ID)
	if err != nil {
		t.Fatalf("GetLatestDependencyGraph: %v", err)
	}
	if latest.CommitSHA != graph.CommitSHA || latest.Source != graph.Source || len(latest.Edges) != 3 {
		t.Fatalf("unexpected latest graph: %+v", latest)
	}
	var metadataJSON string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'repo.dependency_graph_updated' AND scope_id = ? ORDER BY id DESC LIMIT 1`, repo.ID,
	).Scan(&metadataJSON); err != nil {
		t.Fatalf("load graph audit: %v", err)
	}
	if !strings.Contains(metadataJSON, `"source":"local_checkin"`) || !strings.Contains(metadataJSON, `"edgeCount":3`) ||
		!strings.Contains(metadataJSON, `"commitSha":"`+head.HeadCommitSHA+`"`) {
		t.Fatalf("unexpected graph audit: %s", metadataJSON)
	}

	// Read/write permissions.
	bob := rbacUser(t, fx, "bob")
	alice := rbacUser(t, fx, "alice")
	dave := rbacUser(t, fx, "dave")
	assignTeamMembers(t, fx, owner, "work", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	if _, err := fx.service.GetLatestDependencyGraph(ctx, bob, repo.ID); err != nil {
		t.Fatalf("bob GetLatestDependencyGraph: %v", err)
	}
	if _, err := fx.service.GetLatestDependencyGraph(ctx, dave, repo.ID); model.Code(err) != "forbidden" {
		t.Fatalf("dave graph read code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.IngestDependencyGraph(ctx, alice, repo.ID, service.DependencyGraphInput{
		CommitSHA: head.HeadCommitSHA, Source: "local_checkin",
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice graph ingest code = %q, want forbidden", model.Code(err))
	}

	// Invalid graph updates reject deterministically and keep the last graph.
	invalidCases := []struct {
		name  string
		input service.DependencyGraphInput
		code  string
	}{
		{"bad source", service.DependencyGraphInput{CommitSHA: head.HeadCommitSHA, Source: "manual"}, "invalid_dependency_graph"},
		{"bad path", service.DependencyGraphInput{CommitSHA: head.HeadCommitSHA, Source: "local_checkin", Edges: []model.DependencyEdge{{Path: "../x", DependsOn: []string{"a"}}}}, "invalid_dependency_graph"},
		{"bad dependency", service.DependencyGraphInput{CommitSHA: head.HeadCommitSHA, Source: "local_checkin", Edges: []model.DependencyEdge{{Path: "a", DependsOn: []string{"../b"}}}}, "invalid_dependency_graph"},
		{"duplicate edge", service.DependencyGraphInput{CommitSHA: head.HeadCommitSHA, Source: "local_checkin", Edges: []model.DependencyEdge{{Path: "a"}, {Path: "a"}}}, "invalid_dependency_graph"},
		{"duplicate dependency", service.DependencyGraphInput{CommitSHA: head.HeadCommitSHA, Source: "local_checkin", Edges: []model.DependencyEdge{{Path: "a", DependsOn: []string{"b", "b"}}}}, "invalid_dependency_graph"},
		{"self dependency", service.DependencyGraphInput{CommitSHA: head.HeadCommitSHA, Source: "local_checkin", Edges: []model.DependencyEdge{{Path: "a", DependsOn: []string{"a"}}}}, "invalid_dependency_graph"},
		{"malformed commit", service.DependencyGraphInput{CommitSHA: "abc", Source: "local_checkin"}, "invalid_commit"},
		{"missing commit", service.DependencyGraphInput{CommitSHA: strings.Repeat("f", 40), Source: "local_checkin"}, "invalid_commit"},
	}
	for _, tc := range invalidCases {
		if _, err := fx.service.IngestDependencyGraph(ctx, owner, repo.ID, tc.input, apiMeta()); model.Code(err) != tc.code {
			t.Fatalf("%s code = %q, want %q (err=%v)", tc.name, model.Code(err), tc.code, err)
		}
	}
	stillLatest, err := fx.service.GetLatestDependencyGraph(ctx, owner, repo.ID)
	if err != nil || stillLatest.CommitSHA != head.HeadCommitSHA || len(stillLatest.Edges) != 3 {
		t.Fatalf("invalid graph overwrote latest: %+v err=%v", stillLatest, err)
	}

	// Newer graph for a newer commit becomes latest (source runner_engine).
	newCommit := seedRepoFile(t, fx, owner, repo.ID, "parts/c.FCStd", "seed-c", []byte("c\n"))
	time.Sleep(2 * time.Millisecond)
	second, err := fx.service.IngestDependencyGraph(ctx, owner, repo.ID, service.DependencyGraphInput{
		CommitSHA: newCommit, Source: "runner_engine",
		Edges: []model.DependencyEdge{{Path: "assemblies/top.FCStd", DependsOn: []string{"parts/c.FCStd"}}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("second IngestDependencyGraph: %v", err)
	}
	if second.CommitSHA != newCommit || second.Source != "runner_engine" {
		t.Fatalf("unexpected second graph: %+v", second)
	}
	latest, err = fx.service.GetLatestDependencyGraph(ctx, owner, repo.ID)
	if err != nil || latest.CommitSHA != newCommit || latest.Source != "runner_engine" || len(latest.Edges) != 1 {
		t.Fatalf("latest after second graph = %+v err=%v", latest, err)
	}
	var graphRows int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM repo_dependency_graph WHERE repo_id = ?`, repo.ID).Scan(&graphRows); err != nil || graphRows != 2 {
		t.Fatalf("graph rows = %d err=%v, want 2", graphRows, err)
	}
}

func TestDependencyCheckoutAtomicPartialExcludeAndAppend(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	ownedProject(t, fx, owner, "work", "private")
	repo, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	mainCommit := seedFilesBatch(t, fx, owner, repo.ID, "seed-deps-files", map[string][]byte{
		"assemblies/top.FCStd": []byte("top\n"),
		"parts/a.FCStd":        []byte("a\n"),
		"parts/b.FCStd":        []byte("b\n"),
		"library/bolt.FCStd":   []byte("bolt\n"),
		"shared/x.FCStd":       []byte("x\n"),
	})
	if _, err := fx.service.IngestDependencyGraph(ctx, owner, repo.ID, service.DependencyGraphInput{
		CommitSHA: mainCommit, Source: "local_checkin", Edges: testDependencyEdges(),
	}, apiMeta()); err != nil {
		t.Fatalf("IngestDependencyGraph: %v", err)
	}

	// Atomic dependency checkout locks roots plus transitive children, skipping exclude_paths.
	atomic, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{
		Scope: "dependencies", Paths: []string{"assemblies/top.FCStd"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("dependency checkout: %v", err)
	}
	if atomic.LockScope != "dependencies" || atomic.LockGroupID == "" || atomic.Partial ||
		len(atomic.Conflicts) != 0 || len(atomic.ExcludedPaths) != 1 || atomic.ExcludedPaths[0] != "library/bolt.FCStd" {
		t.Fatalf("unexpected atomic dependency checkout: %+v", atomic)
	}
	for _, path := range []string{"assemblies/top.FCStd", "parts/a.FCStd", "parts/b.FCStd", "shared/x.FCStd"} {
		file := lockedCheckoutFile(t, atomic, path)
		if !file.Locked || !file.Writable || file.LockID == nil || file.LockGroupID != atomic.LockGroupID {
			t.Fatalf("expected locked/writable %s: %+v", path, file)
		}
	}
	excludedFile := lockedCheckoutFile(t, atomic, "library/bolt.FCStd")
	if excludedFile.Locked || excludedFile.Writable {
		t.Fatalf("excluded file must be read-only: %+v", excludedFile)
	}
	groupLocks, err := fx.store.GetLockGroup(ctx, repo.ID, atomic.LockGroupID)
	if err != nil {
		t.Fatalf("GetLockGroup atomic: %v", err)
	}
	lockPaths := []string{}
	for _, lock := range groupLocks {
		lockPaths = append(lockPaths, lock.Path)
		if lock.Scope != "dependencies" || lock.ExpiresAt == nil {
			t.Fatalf("unexpected lock row: %+v", lock)
		}
	}
	if strings.Join(lockPaths, ",") != "assemblies/top.FCStd,parts/a.FCStd,parts/b.FCStd,shared/x.FCStd" {
		t.Fatalf("dependency lock paths = %v", lockPaths)
	}
	mustRelease(t, fx, owner, repo.ID, atomic.LockGroupID)

	// All-or-nothing conflict: no new locks are left behind.
	aliceLock := mustCheckout(t, fx, alice, repo.ID, "parts/a.FCStd")
	_, err = fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{
		Scope: "dependencies", Paths: []string{"assemblies/top.FCStd"},
	}, apiMeta())
	if model.Code(err) != "lock_conflict" {
		t.Fatalf("dependency atomic conflict code = %q, want lock_conflict (err=%v)", model.Code(err), err)
	}
	var conflictErr *model.Error
	if !errorsAs(err, &conflictErr) || conflictErr.Details["path"] != "parts/a.FCStd" || conflictErr.Details["ownerId"] != alice.ID {
		t.Fatalf("unexpected dependency conflict detail: %+v", conflictErr)
	}
	if active, err := fx.store.ActiveLocksForRepoOwner(ctx, repo.ID, owner.ID, time.Now().UTC()); err != nil || len(active) != 0 {
		t.Fatalf("atomic failure leaked locks: %+v err=%v", active, err)
	}
	mustRelease(t, fx, alice, repo.ID, aliceLock.LockGroupID)

	// Partial checkout locks the available subset and reports conflicts deterministically.
	aliceLock = mustCheckout(t, fx, alice, repo.ID, "parts/b.FCStd")
	partial, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{
		Scope: "dependencies", Paths: []string{"assemblies/top.FCStd"}, Partial: true,
	}, apiMeta())
	if err != nil {
		t.Fatalf("partial dependency checkout: %v", err)
	}
	if !partial.Partial || partial.LockGroupID == "" || len(partial.Conflicts) != 1 {
		t.Fatalf("unexpected partial checkout: %+v", partial)
	}
	if partial.Conflicts[0].Path != "parts/b.FCStd" || partial.Conflicts[0].OwnerID != alice.ID ||
		partial.Conflicts[0].LockGroupID != aliceLock.LockGroupID {
		t.Fatalf("unexpected partial conflict: %+v", partial.Conflicts[0])
	}
	if len(partial.ExcludedPaths) != 1 || partial.ExcludedPaths[0] != "library/bolt.FCStd" {
		t.Fatalf("unexpected partial excluded paths: %+v", partial.ExcludedPaths)
	}
	if file := lockedCheckoutFile(t, partial, "parts/b.FCStd"); file.Locked || file.Writable {
		t.Fatalf("conflicting path must stay read-only: %+v", file)
	}
	for _, path := range []string{"assemblies/top.FCStd", "parts/a.FCStd", "shared/x.FCStd"} {
		if file := lockedCheckoutFile(t, partial, path); !file.Locked || !file.Writable {
			t.Fatalf("expected partial lock on %s: %+v", path, file)
		}
	}
	partialLocks, err := fx.store.GetLockGroup(ctx, repo.ID, partial.LockGroupID)
	if err != nil || len(partialLocks) != 3 {
		t.Fatalf("partial lock rows = %+v err=%v", partialLocks, err)
	}
	mustRelease(t, fx, owner, repo.ID, partial.LockGroupID)
	mustRelease(t, fx, alice, repo.ID, aliceLock.LockGroupID)

	// Central append locking expands from existing/new roots without client graph resolution.
	appendBase, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{
		Scope: "dependencies", Paths: []string{"parts/a.FCStd"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("append base checkout: %v", err)
	}
	if appendBase.LockGroupID == "" {
		t.Fatal("append base missing lock group")
	}
	appended, err := fx.service.CheckoutAppend(ctx, owner, repo.ID, service.CheckoutAppendInput{
		LockGroupID: appendBase.LockGroupID, Paths: []string{"parts/b.FCStd"}, Branch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CheckoutAppend: %v", err)
	}
	if appended.LockGroupID != appendBase.LockGroupID || appended.LockScope != "dependencies" || appended.Partial {
		t.Fatalf("unexpected append result: %+v", appended)
	}
	for _, path := range []string{"assemblies/top.FCStd", "parts/a.FCStd", "parts/b.FCStd", "shared/x.FCStd"} {
		if file := lockedCheckoutFile(t, appended, path); !file.Locked || !file.Writable {
			t.Fatalf("expected appended lock on %s: %+v", path, file)
		}
	}
	if file := lockedCheckoutFile(t, appended, "library/bolt.FCStd"); file.Locked || file.Writable {
		t.Fatalf("append leaked excluded library path: %+v", file)
	}
	groupLocks, err = fx.store.GetLockGroup(ctx, repo.ID, appendBase.LockGroupID)
	if err != nil || len(groupLocks) != 4 {
		t.Fatalf("append lock rows = %+v err=%v", groupLocks, err)
	}
	mustRelease(t, fx, owner, repo.ID, appendBase.LockGroupID)

	// Append partial conflict keeps the existing group and reports the conflict.
	appendPartialBase, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{
		Scope: "dependencies", Paths: []string{"parts/a.FCStd"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("append partial base: %v", err)
	}
	aliceTop := mustCheckout(t, fx, alice, repo.ID, "assemblies/top.FCStd")
	appendPartial, err := fx.service.CheckoutAppend(ctx, owner, repo.ID, service.CheckoutAppendInput{
		LockGroupID: appendPartialBase.LockGroupID, Paths: []string{"assemblies/top.FCStd"}, Partial: true,
	}, apiMeta())
	if err != nil {
		t.Fatalf("append partial: %v", err)
	}
	if !appendPartial.Partial || appendPartial.LockGroupID != appendPartialBase.LockGroupID ||
		len(appendPartial.Conflicts) != 1 || appendPartial.Conflicts[0].Path != "assemblies/top.FCStd" ||
		appendPartial.Conflicts[0].OwnerID != alice.ID {
		t.Fatalf("unexpected append partial: %+v", appendPartial)
	}
	// Foreign actor and unknown group are rejected.
	if _, err := fx.service.CheckoutAppend(ctx, alice, repo.ID, service.CheckoutAppendInput{
		LockGroupID: appendPartialBase.LockGroupID, Paths: []string{"shared/x.FCStd"},
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("foreign append code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.CheckoutAppend(ctx, owner, repo.ID, service.CheckoutAppendInput{
		LockGroupID: "unknown-group", Paths: []string{"shared/x.FCStd"},
	}, apiMeta()); model.Code(err) != "not_found" {
		t.Fatalf("unknown append group code = %q, want not_found", model.Code(err))
	}
	mustRelease(t, fx, owner, repo.ID, appendPartialBase.LockGroupID)
	mustRelease(t, fx, alice, repo.ID, aliceTop.LockGroupID)

	// Compiled lock policy exclude_paths changes dependency expansion.
	defaultFiles, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("default template files: %v", err)
	}
	lockPolicy := strings.Replace(string(defaultFiles["policies/lock.yaml"]), "  - library/**\n", "  - library/**\n  - parts/b.FCStd\n", 1)
	if lockPolicy == string(defaultFiles["policies/lock.yaml"]) {
		t.Fatal("failed to modify lock exclude paths")
	}
	projectState, err := fx.service.GetProject(ctx, owner, "work")
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	updateConfigFile(t, fx, owner, projectState.ConfigRepoID, "policies/lock.yaml", []byte(lockPolicy), "lock-exclude-parts-b")
	excludedCheckout, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{
		Scope: "dependencies", Paths: []string{"assemblies/top.FCStd"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("checkout with custom excludes: %v", err)
	}
	if len(excludedCheckout.ExcludedPaths) != 2 || excludedCheckout.ExcludedPaths[0] != "library/bolt.FCStd" ||
		excludedCheckout.ExcludedPaths[1] != "parts/b.FCStd" {
		t.Fatalf("custom excluded paths = %+v", excludedCheckout.ExcludedPaths)
	}
	if file := lockedCheckoutFile(t, excludedCheckout, "parts/b.FCStd"); file.Locked || file.Writable {
		t.Fatalf("custom excluded path must not be locked: %+v", file)
	}
	mustRelease(t, fx, owner, repo.ID, excludedCheckout.LockGroupID)

	// Invalid lock policy snapshot surfaces deterministic diagnostics without persisting.
	snapshot := defaultSnapshot(t)
	snapshot["policies/lock.yaml"] = strings.Replace(snapshot["policies/lock.yaml"], "lease_hours: 24", "lease_hours: 0", 1)
	validation, err := fx.service.ValidateProjectPolicy(ctx, owner, "work", snapshot)
	if err != nil {
		t.Fatalf("ValidateProjectPolicy invalid lock policy: %v", err)
	}
	if validation.Valid || !hasPolicyDiagnostic(validation, "invalid_value", "policies/lock.yaml", "lease_hours") {
		t.Fatalf("expected invalid lease_hours diagnostic: %+v", validation)
	}
}

func TestLockPolicyLeasesHeartbeatTransferForceUnlock(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	carol := rbacUser(t, fx, "carol")
	dave := rbacUser(t, fx, "dave")
	project := ownedProject(t, fx, owner, "work", "private")
	_ = project
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	repo, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, "work", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})
	mainCommit := seedRepoFile(t, fx, owner, repo.ID, "docs/file.txt", "seed-locks-file", []byte("file\n"))

	// Default compiled policy lease_hours=24 applies to checkout locks.
	leaseCheckout := mustCheckout(t, fx, owner, repo.ID, "docs/file.txt")
	leaseLocks, err := fx.store.GetLockGroup(ctx, repo.ID, leaseCheckout.LockGroupID)
	if err != nil || len(leaseLocks) != 1 || leaseLocks[0].ExpiresAt == nil {
		t.Fatalf("default lease lock = %+v err=%v", leaseLocks, err)
	}
	firstExpiry, err := time.Parse(time.RFC3339Nano, *leaseLocks[0].ExpiresAt)
	if err != nil {
		t.Fatalf("parse lease expiry: %v", err)
	}
	if delta := time.Until(firstExpiry); delta < 23*time.Hour || delta > 25*time.Hour {
		t.Fatalf("unexpected default lease delta: %v", delta)
	}
	time.Sleep(2 * time.Millisecond)
	heartbeat, err := fx.service.HeartbeatLocks(ctx, owner, repo.ID, service.LockHeartbeatInput{LockGroupID: leaseCheckout.LockGroupID}, apiMeta())
	if err != nil {
		t.Fatalf("HeartbeatLocks: %v", err)
	}
	if len(heartbeat.ExtendedPaths) != 1 || heartbeat.ExtendedPaths[0] != "docs/file.txt" || heartbeat.ExpiresAt == nil {
		t.Fatalf("unexpected heartbeat result: %+v", heartbeat)
	}
	renewedExpiry, err := time.Parse(time.RFC3339Nano, *heartbeat.ExpiresAt)
	if err != nil || !renewedExpiry.After(firstExpiry) {
		t.Fatalf("heartbeat did not extend lease: old=%v new=%v err=%v", firstExpiry, renewedExpiry, err)
	}
	// Non-owner/non-writer heartbeat behavior.
	if _, err := fx.service.HeartbeatLocks(ctx, bob, repo.ID, service.LockHeartbeatInput{LockGroupID: leaseCheckout.LockGroupID}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob heartbeat code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.HeartbeatLocks(ctx, alice, repo.ID, service.LockHeartbeatInput{LockGroupID: leaseCheckout.LockGroupID}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice foreign heartbeat code = %q, want forbidden", model.Code(err))
	}
	allHeartbeat, err := fx.service.HeartbeatLocks(ctx, owner, repo.ID, service.LockHeartbeatInput{}, apiMeta())
	if err != nil || len(allHeartbeat.ExtendedPaths) != 1 {
		t.Fatalf("all-lock heartbeat = %+v err=%v", allHeartbeat, err)
	}
	mustRelease(t, fx, owner, repo.ID, leaseCheckout.LockGroupID)

	// Every check-in extends the actor's active finite leases.
	extendCheckout := mustCheckout(t, fx, owner, repo.ID, "docs/extend.txt")
	oneHour := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	if _, err := fx.db.ExecContext(ctx, `UPDATE file_locks SET expires_at = ? WHERE repo_id = ? AND lock_group_id = ?`, oneHour, repo.ID, extendCheckout.LockGroupID); err != nil {
		t.Fatalf("shorten lock lease: %v", err)
	}
	extendDigest := uploadObject(t, fx, []byte("extend\n"))
	if _, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		BaseCommitSHA: mainCommit, IdempotencyKey: "extend-lease-checkin",
		Changes: []model.CheckinChange{{Path: "docs/extend.txt", Action: "add", SHA256: extendDigest}},
	}, apiMeta()); err != nil {
		t.Fatalf("checkin for lease extension: %v", err)
	}
	extendedLocks, err := fx.store.GetLockGroup(ctx, repo.ID, extendCheckout.LockGroupID)
	if err != nil || len(extendedLocks) != 1 || extendedLocks[0].ExpiresAt == nil {
		t.Fatalf("extended lock = %+v err=%v", extendedLocks, err)
	}
	extendedExpiry, err := time.Parse(time.RFC3339Nano, *extendedLocks[0].ExpiresAt)
	if err != nil {
		t.Fatalf("parse extended expiry: %v", err)
	}
	shortExpiry, _ := time.Parse(time.RFC3339Nano, oneHour)
	if !extendedExpiry.After(shortExpiry.Add(20 * time.Hour)) {
		t.Fatalf("checkin did not extend lease: short=%v extended=%v", shortExpiry, extendedExpiry)
	}
	mustRelease(t, fx, owner, repo.ID, extendCheckout.LockGroupID)

	// lease_hours: null makes new locks indefinite.
	defaultFiles, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("default template files: %v", err)
	}
	nullLease := strings.Replace(string(defaultFiles["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: null", 1)
	if nullLease == string(defaultFiles["policies/lock.yaml"]) {
		t.Fatal("failed to build null lease policy")
	}
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "policies/lock.yaml", []byte(nullLease), "lock-lease-null")
	indefiniteCheckout := mustCheckout(t, fx, owner, repo.ID, "docs/indefinite.txt")
	indefiniteLocks, err := fx.store.GetLockGroup(ctx, repo.ID, indefiniteCheckout.LockGroupID)
	if err != nil || len(indefiniteLocks) != 1 || indefiniteLocks[0].ExpiresAt != nil {
		t.Fatalf("indefinite lease lock = %+v err=%v", indefiniteLocks, err)
	}
	indefiniteHeartbeat, err := fx.service.HeartbeatLocks(ctx, owner, repo.ID, service.LockHeartbeatInput{LockGroupID: indefiniteCheckout.LockGroupID}, apiMeta())
	if err != nil || indefiniteHeartbeat.ExpiresAt != nil || len(indefiniteHeartbeat.ExtendedPaths) != 1 {
		t.Fatalf("indefinite heartbeat = %+v err=%v", indefiniteHeartbeat, err)
	}
	mustRelease(t, fx, owner, repo.ID, indefiniteCheckout.LockGroupID)

	// Expired locks are reclaimed on acquisition with repo.lock_expired audit.
	past := time.Now().UTC().Add(-time.Hour)
	if _, err := fx.store.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: alice.ID, LockGroupID: "expired-acquire", Branch: "main",
		Paths: []string{"docs/expired.txt"}, ExpiresAt: &past, Origin: audit.OriginAPI,
		IPAddress: "127.0.0.1", Now: past.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("seed expired lock: %v", err)
	}
	reclaimCheckout := mustCheckout(t, fx, owner, repo.ID, "docs/expired.txt")
	var expiredAudit string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'repo.lock_expired' AND metadata_json LIKE '%docs/expired.txt%' ORDER BY id DESC LIMIT 1`,
	).Scan(&expiredAudit); err != nil {
		t.Fatalf("load acquire expiry audit: %v", err)
	}
	if !strings.Contains(expiredAudit, `"ownerId":`+intString(alice.ID)) || !strings.Contains(expiredAudit, `"lockGroupId":"expired-acquire"`) {
		t.Fatalf("unexpected expiry audit: %s", expiredAudit)
	}
	mustRelease(t, fx, owner, repo.ID, reclaimCheckout.LockGroupID)
	// Expired locks are also released by recovery with audit.
	if _, err := fx.store.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: alice.ID, LockGroupID: "expired-recovery", Branch: "main",
		Paths: []string{"docs/expired2.txt"}, ExpiresAt: &past, Origin: audit.OriginAPI,
		IPAddress: "127.0.0.1", Now: past.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("seed recovery expired lock: %v", err)
	}
	recovery, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC(), IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
	})
	if err != nil || recovery.ExpiredLocks < 1 {
		t.Fatalf("RunRecovery expiry = %+v err=%v", recovery, err)
	}
	var recoveryExpiredAudit string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'repo.lock_expired' AND metadata_json LIKE '%docs/expired2.txt%' ORDER BY id DESC LIMIT 1`,
	).Scan(&recoveryExpiredAudit); err != nil {
		t.Fatalf("load recovery expiry audit: %v", err)
	}

	// Lock transfer authority, target validation, CAS-free ownership update, and audit.
	aliceTransferCheckout := mustCheckout(t, fx, alice, repo.ID, "docs/transfer.txt")
	transferLocks, err := fx.store.GetLockGroup(ctx, repo.ID, aliceTransferCheckout.LockGroupID)
	if err != nil || len(transferLocks) != 1 {
		t.Fatalf("transfer source lock = %+v err=%v", transferLocks, err)
	}
	transferLock := transferLocks[0]
	if _, err := fx.service.TransferLock(ctx, alice, repo.ID, transferLock.ID, service.LockTransferInput{UserID: owner.ID}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice transfer code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.TransferLock(ctx, owner, repo.ID, transferLock.ID, service.LockTransferInput{Username: "ghost"}, apiMeta()); model.Code(err) != "user_not_found" {
		t.Fatalf("ghost transfer code = %q, want user_not_found", model.Code(err))
	}
	if _, err := fx.service.TransferLock(ctx, owner, repo.ID, transferLock.ID, service.LockTransferInput{UserID: dave.ID}, apiMeta()); model.Code(err) != "invalid_transfer_target" {
		t.Fatalf("dave transfer code = %q, want invalid_transfer_target", model.Code(err))
	}
	if _, err := fx.service.TransferLock(ctx, owner, repo.ID, transferLock.ID, service.LockTransferInput{UserID: bob.ID}, apiMeta()); model.Code(err) != "invalid_transfer_target" {
		t.Fatalf("bob transfer code = %q, want invalid_transfer_target", model.Code(err))
	}
	transferred, err := fx.service.TransferLock(ctx, owner, repo.ID, transferLock.ID, service.LockTransferInput{UserID: owner.ID}, apiMeta())
	if err != nil {
		t.Fatalf("TransferLock: %v", err)
	}
	if transferred.ID != transferLock.ID || transferred.OwnerID != owner.ID || transferred.Path != "docs/transfer.txt" {
		t.Fatalf("unexpected transferred lock: %+v", transferred)
	}
	var transferAudit string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'repo.lock_transferred' AND scope_id = ? ORDER BY id DESC LIMIT 1`, repo.ID,
	).Scan(&transferAudit); err != nil {
		t.Fatalf("load transfer audit: %v", err)
	}
	if !strings.Contains(transferAudit, `"fromUserId":`+intString(alice.ID)) || !strings.Contains(transferAudit, `"toUserId":`+intString(owner.ID)) ||
		!strings.Contains(transferAudit, `"path":"docs/transfer.txt"`) {
		t.Fatalf("unexpected transfer audit: %s", transferAudit)
	}
	mustRelease(t, fx, owner, repo.ID, aliceTransferCheckout.LockGroupID)
	// Transfer to the current owner is rejected.
	ownerOwnCheckout := mustCheckout(t, fx, owner, repo.ID, "docs/transfer2.txt")
	ownerOwnLocks, err := fx.store.GetLockGroup(ctx, repo.ID, ownerOwnCheckout.LockGroupID)
	if err != nil || len(ownerOwnLocks) != 1 {
		t.Fatalf("owner transfer source = %+v err=%v", ownerOwnLocks, err)
	}
	if _, err := fx.service.TransferLock(ctx, owner, repo.ID, ownerOwnLocks[0].ID, service.LockTransferInput{UserID: owner.ID}, apiMeta()); model.Code(err) != "invalid_transfer_target" {
		t.Fatalf("same-owner transfer code = %q, want invalid_transfer_target", model.Code(err))
	}
	mustRelease(t, fx, owner, repo.ID, ownerOwnCheckout.LockGroupID)

	// Force unlock via group deletion requires compiled force_unlock permission.
	aliceForce := mustCheckout(t, fx, alice, repo.ID, "docs/force.txt")
	if _, err := fx.service.ReleaseLockGroup(ctx, bob, repo.ID, aliceForce.LockGroupID, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob force unlock code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ReleaseLockGroup(ctx, carol, repo.ID, aliceForce.LockGroupID, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("carol force unlock code = %q, want forbidden", model.Code(err))
	}
	forced, err := fx.service.ReleaseLockGroup(ctx, owner, repo.ID, aliceForce.LockGroupID, apiMeta())
	if err != nil {
		t.Fatalf("owner force unlock: %v", err)
	}
	if len(forced.ReleasedPaths) != 1 || forced.ReleasedPaths[0] != "docs/force.txt" {
		t.Fatalf("unexpected force unlock result: %+v", forced)
	}
	var forceAudit string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'repo.lock_force_unlocked' AND scope_id = ? ORDER BY id DESC LIMIT 1`, repo.ID,
	).Scan(&forceAudit); err != nil {
		t.Fatalf("load force unlock audit: %v", err)
	}
	if !strings.Contains(forceAudit, `"lockGroupId":"`+aliceForce.LockGroupID+`"`) ||
		!strings.Contains(forceAudit, `"paths":["docs/force.txt"]`) ||
		!strings.Contains(forceAudit, `"ownerIds":[`+intString(alice.ID)+`]`) {
		t.Fatalf("unexpected force unlock audit: %s", forceAudit)
	}
	if _, err := fx.service.ReleaseLockGroup(ctx, alice, repo.ID, aliceForce.LockGroupID, apiMeta()); model.Code(err) != "not_found" {
		t.Fatalf("released force group code = %q, want not_found", model.Code(err))
	}

	// Compiled policy force_unlock authority change grants manager force-unlock.
	transferAuthority := strings.Replace(nullLease, "permission: locks:force_unlock", "permission: locks:transfer", 1)
	if transferAuthority == nullLease {
		t.Fatal("failed to change force_unlock permission")
	}
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "policies/lock.yaml", []byte(transferAuthority), "lock-force-transfer")
	aliceForce2 := mustCheckout(t, fx, alice, repo.ID, "docs/force2.txt")
	if _, err := fx.service.ReleaseLockGroup(ctx, carol, repo.ID, aliceForce2.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("manager force unlock under changed policy: %v", err)
	}
}
