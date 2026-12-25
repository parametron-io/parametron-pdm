package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

func TestCreateUserAndMembershipReplacementAudits(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	owner := bootstrapUser(t, st)
	project := createProject(t, st, owner.ID, "team-project", model.VisibilityPrivate)

	alice, err := st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil || alice.ID == 0 || alice.Username != "alice" {
		t.Fatalf("CreateUser(alice): %+v err=%v", alice, err)
	}
	if _, err := st.CreateUser(ctx, "alice", "other@example.test", false); model.Code(err) != "user_exists" {
		t.Fatalf("duplicate user code = %q, want user_exists", model.Code(err))
	}
	if loaded, err := st.GetUserByID(ctx, alice.ID); err != nil || loaded != alice {
		t.Fatalf("GetUserByID = %+v err=%v", loaded, err)
	}
	if _, err := st.GetUserByID(ctx, 9999); model.Code(err) != "user_not_found" {
		t.Fatalf("missing user code = %q, want user_not_found", model.Code(err))
	}
	bob, err := st.CreateUser(ctx, "bob", "bob@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser(bob): %v", err)
	}

	now := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	added, removed, err := st.ReplaceTeamMembers(ctx, store.ReplaceTeamMembersParams{
		ProjectID: project.ID, TeamSlug: "mechanical", UserIDs: []int64{bob.ID, alice.ID, bob.ID},
		AssignedBy: owner.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	})
	if err != nil {
		t.Fatalf("ReplaceTeamMembers: %v", err)
	}
	if len(added) != 2 || added[0] != alice.ID || added[1] != bob.ID || len(removed) != 0 {
		t.Fatalf("unexpected added/removed: added=%v removed=%v", added, removed)
	}
	members, err := st.ListTeamMembers(ctx, project.ID, "mechanical")
	if err != nil {
		t.Fatalf("ListTeamMembers: %v", err)
	}
	if len(members) != 2 || members[0].UserID != alice.ID || members[0].Username != "alice" ||
		members[0].AssignedBy == nil || *members[0].AssignedBy != owner.ID || members[1].UserID != bob.ID {
		t.Fatalf("unexpected members: %+v", members)
	}
	slugs, err := st.ListUserTeamSlugs(ctx, project.ID, alice.ID)
	if err != nil || len(slugs) != 1 || slugs[0] != "mechanical" {
		t.Fatalf("ListUserTeamSlugs = %v err=%v", slugs, err)
	}
	all, err := st.ListProjectMemberships(ctx, project.ID)
	if err != nil || len(all) != 2 || all[0].TeamSlug != "mechanical" || all[0].UserID != alice.ID {
		t.Fatalf("ListProjectMemberships = %+v err=%v", all, err)
	}

	// Replace with only bob removes alice.
	added, removed, err = st.ReplaceTeamMembers(ctx, store.ReplaceTeamMembersParams{
		ProjectID: project.ID, TeamSlug: "mechanical", UserIDs: []int64{bob.ID},
		AssignedBy: owner.ID, Origin: audit.OriginAPI, Now: now,
	})
	if err != nil {
		t.Fatalf("ReplaceTeamMembers second: %v", err)
	}
	if len(added) != 0 || len(removed) != 1 || removed[0] != alice.ID {
		t.Fatalf("unexpected second added/removed: added=%v removed=%v", added, removed)
	}

	var metadataJSON string
	if err := db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'project.team_members_updated' ORDER BY id ASC LIMIT 1`,
	).Scan(&metadataJSON); err != nil {
		t.Fatalf("load membership audit: %v", err)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataJSON), &metadata); err != nil {
		t.Fatalf("decode membership audit: %v", err)
	}
	if metadata["teamSlug"] != "mechanical" {
		t.Fatalf("unexpected audit metadata: %+v", metadata)
	}
	var auditCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'project.team_members_updated'`).Scan(&auditCount); err != nil || auditCount != 2 {
		t.Fatalf("membership audit count = %d err=%v, want 2", auditCount, err)
	}

	if _, _, err := st.ReplaceTeamMembers(ctx, store.ReplaceTeamMembersParams{
		ProjectID: project.ID, TeamSlug: "mechanical", UserIDs: []int64{9999}, AssignedBy: owner.ID,
	}); model.Code(err) != "user_not_found" {
		t.Fatalf("missing user membership code = %q, want user_not_found (err=%v)", model.Code(err), err)
	}
}

func TestRepoMetadataValuesStoreAndAudit(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	owner := bootstrapUser(t, st)
	createProject(t, st, owner.ID, "metadata-project", model.VisibilityPrivate)
	repo, err := st.CreateRepository(ctx, store.CreateRepositoryParams{
		ProjectSlug: "metadata-project", Slug: "part-x", DefaultBranch: "main",
		Visibility: model.VisibilityPrivate, ActorID: owner.ID, Origin: audit.OriginAPI,
	}, nil)
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	now := time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
	if err := st.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repo.ID, FieldKey: "status", ValueJSON: `"in-revision"`,
		UpdatedBy: owner.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	}); err != nil {
		t.Fatalf("SetRepoMetadataValue: %v", err)
	}
	if err := st.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repo.ID, FieldKey: "priority", ValueJSON: `"high"`, UpdatedBy: owner.ID, Now: now,
	}); err != nil {
		t.Fatalf("SetRepoMetadataValue second: %v", err)
	}
	if err := st.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repo.ID, FieldKey: "bad", ValueJSON: `{not json`,
	}); model.Code(err) != "invalid_request" {
		t.Fatalf("invalid metadata code = %q, want invalid_request", model.Code(err))
	}
	values, err := st.GetRepoMetadataValues(ctx, repo.ID)
	if err != nil || len(values) != 2 || string(values["status"]) != `"in-revision"` || string(values["priority"]) != `"high"` {
		t.Fatalf("GetRepoMetadataValues = %v err=%v", values, err)
	}
	value, found, err := st.GetRepoMetadataValue(ctx, repo.ID, "status")
	if err != nil || !found || string(value) != `"in-revision"` {
		t.Fatalf("GetRepoMetadataValue = %q found=%v err=%v", value, found, err)
	}
	if _, found, err := st.GetRepoMetadataValue(ctx, repo.ID, "missing"); err != nil || found {
		t.Fatalf("missing metadata value found=%v err=%v", found, err)
	}
	var metadataJSON string
	if err := db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'repo.metadata_changed' ORDER BY id ASC LIMIT 1`,
	).Scan(&metadataJSON); err != nil {
		t.Fatalf("load metadata audit: %v", err)
	}
	if !strings.Contains(metadataJSON, `"fieldKey":"status"`) || !strings.Contains(metadataJSON, `"value":"in-revision"`) {
		t.Fatalf("unexpected metadata audit: %s", metadataJSON)
	}
	var auditCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.metadata_changed'`).Scan(&auditCount); err != nil || auditCount != 2 {
		t.Fatalf("metadata audit count = %d err=%v, want 2", auditCount, err)
	}
}
