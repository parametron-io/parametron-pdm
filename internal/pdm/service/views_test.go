package service_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func viewRaw(value any) json.RawMessage {
	data, _ := json.Marshal(value)
	return data
}

func TestProjectManagerViewsBoardTableRoadmapFiltersAndVisibility(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	carol := rbacUser(t, fx, "carol")
	dave := rbacUser(t, fx, "dave")
	project := ownedProject(t, fx, owner, "portfolio", "private")
	assignTeamMembers(t, fx, owner, "portfolio", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, "portfolio", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	assignTeamMembers(t, fx, owner, "portfolio", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})

	repoA, err := fx.service.CreateRepository(ctx, owner, "portfolio", service.CreateRepositoryInput{Slug: "part-a"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository part-a: %v", err)
	}
	repoB, err := fx.service.CreateRepository(ctx, owner, "portfolio", service.CreateRepositoryInput{Slug: "part-b"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository part-b: %v", err)
	}
	repoC, err := fx.service.CreateRepository(ctx, owner, "portfolio", service.CreateRepositoryInput{Slug: "part-c"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository part-c: %v", err)
	}
	commitA := seedRepoFiles(t, fx, repoA.ID, "views-seed-a", map[string][]byte{"docs/a.txt": []byte("a\n")})
	_ = seedRepoFiles(t, fx, repoB.ID, "views-seed-b", map[string][]byte{"docs/b.txt": []byte("b\n")})
	// Repo metadata: part-a in-progress/high/mechanical/target 2026-02-01.
	if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repoA.ID, service.UpdateRepositoryMetadataInput{Fields: map[string]json.RawMessage{
		"priority":    viewRaw("high"),
		"owner_team":  viewRaw("mechanical"),
		"target_date": viewRaw("2026-02-01"),
	}}, apiMeta()); err != nil {
		t.Fatalf("part-a metadata: %v", err)
	}
	// part-b in-revision (hidden from product-team), low, target 2026-01-15.
	for key, value := range map[string]any{"status": "in-revision", "priority": "low", "target_date": "2026-01-15"} {
		if err := fx.store.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
			RepoID: repoB.ID, FieldKey: key, ValueJSON: string(viewRaw(value)),
			UpdatedBy: owner.ID, Origin: "api", IPAddress: "127.0.0.1", Now: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("part-b metadata %s: %v", key, err)
		}
	}
	// part-c remains planned with default metadata.

	// Create work items + PR across repos: part-a issues 1/2, PR 3, part-b issue 1.
	issue1, err := fx.service.CreateIssue(ctx, owner, repoA.ID, service.CreateIssueInput{
		IssueType: "design-change", Title: "High ECO", Labels: []string{"bug"},
		Fields: map[string]json.RawMessage{
			"card_status": viewRaw("in-review"), "priority": viewRaw("high"),
			"assignee": viewRaw("alice"), "owner_team": viewRaw("mechanical"),
			"due_date": viewRaw("2026-03-01"), "needs_review": viewRaw(true),
		},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue issue1: %v", err)
	}
	issue2, err := fx.service.CreateIssue(ctx, owner, repoA.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "Low defect", Labels: []string{"enhancement"},
		Fields: map[string]json.RawMessage{
			"priority": viewRaw("low"), "assignee": viewRaw("bob"),
			"owner_team": viewRaw("mechanical"), "due_date": viewRaw("2026-02-01"),
		},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue issue2: %v", err)
	}
	issue2, err = fx.service.CloseWorkItem(ctx, owner, repoA.ID, issue2.Number, apiMeta())
	if err != nil || issue2.State != "closed" {
		t.Fatalf("CloseWorkItem issue2 = %+v err=%v", issue2, err)
	}
	if _, err := fx.service.CreateBranch(ctx, owner, repoA.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repoA.ID, "feature", "views-pr-commit", "docs/pr.txt", []byte("pr\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repoA.ID, service.CreatePullRequestInput{
		Title: "Feature PR", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repoA.ID, pr.Number, service.AddPullRequestReviewInput{Status: "commented", Body: "note"}, apiMeta()); err != nil {
		t.Fatalf("AddPullRequestReview: %v", err)
	}
	issue3, err := fx.service.CreateIssue(ctx, owner, repoB.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "Hidden repo defect", Labels: []string{"bug"},
		Fields: map[string]json.RawMessage{
			"priority": viewRaw("high"), "assignee": viewRaw("alice"),
			"owner_team": viewRaw("mechanical"), "due_date": viewRaw("2026-04-01"),
		},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue issue3: %v", err)
	}

	// Live summary: active lock + latest job on part-a.
	checkout := mustCheckout(t, fx, alice, repoA.ID, "docs/locked.txt")
	_ = checkout
	job := createTestJob(t, fx, repoA.ID, service.CreateJobInput{CommitSHA: commitA})
	if _, err := fx.db.ExecContext(ctx, `UPDATE jobs SET status = 'passed' WHERE id = ?`, job.ID); err != nil {
		t.Fatalf("mark job passed: %v", err)
	}
	_ = project
	_ = repoC

	// ---- Repository / portfolio views ----
	board, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "board", service.ProjectViewFilter{})
	if err != nil {
		t.Fatalf("repo board: %v", err)
	}
	if board.Level != "repo" || board.View != "board" || board.GroupField != "status" || board.Total != 3 ||
		len(board.Columns) != 5 || board.Columns[0].Key != "planned" || board.Columns[0].Count != 1 ||
		board.Columns[1].Key != "in-progress" || board.Columns[1].Count != 1 ||
		board.Columns[3].Key != "in-revision" || board.Columns[3].Count != 1 || board.Fields[0].Key != "status" ||
		len(board.Fields[0].Options) != 5 || board.Summary.Repositories != 3 {
		t.Fatalf("unexpected repo board: %+v", board)
	}
	if board.Columns[1].Items[0].RepoSlug != "part-a" || board.Columns[0].Items[0].RepoSlug != "part-c" ||
		board.Columns[3].Items[0].RepoSlug != "part-b" {
		t.Fatalf("repo board column ordering: %+v", board.Columns)
	}
	liveA := board.Columns[1].Items[0].Live
	if liveA.ActiveLocks != 1 || liveA.OpenPullRequests != 1 || liveA.LatestJobID == nil || *liveA.LatestJobID != job.ID || liveA.LatestJobStatus != "passed" {
		t.Fatalf("repo live summary part-a = %+v", liveA)
	}
	if board.Columns[1].Items[0].Fields["target_date"] == nil || board.Columns[1].Items[0].Fields["priority"] == nil {
		t.Fatalf("repo projected fields missing: %+v", board.Columns[1].Items[0].Fields)
	}
	if board.Summary.ActiveLocks != 1 || board.Summary.OpenPullRequests != 1 {
		t.Fatalf("repo board summary live aggregates = %+v", board.Summary)
	}
	// Repo filters and deterministic errors.
	highBoard, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "board", service.ProjectViewFilter{Priority: "high"})
	if err != nil || highBoard.Total != 1 || highBoard.Columns[1].Items[0].RepoSlug != "part-a" {
		t.Fatalf("repo priority filter = %+v err=%v", highBoard, err)
	}
	if statusBoard, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "board", service.ProjectViewFilter{Status: "planned"}); err != nil || statusBoard.Total != 1 || statusBoard.Columns[0].Items[0].RepoSlug != "part-c" {
		t.Fatalf("repo status filter = %+v err=%v", statusBoard, err)
	}
	compactRepoBoard, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "board", service.ProjectViewFilter{Limit: 1, Offset: 1})
	if err != nil || len(compactRepoBoard.Columns) != 5 {
		t.Fatalf("repo board pagination = %+v err=%v", compactRepoBoard, err)
	}
	totalInColumns := 0
	for _, column := range compactRepoBoard.Columns {
		totalInColumns += column.Count
	}
	if totalInColumns != 1 {
		t.Fatalf("paged repo board item count = %d, want 1", totalInColumns)
	}
	for _, tc := range []service.ProjectViewFilter{
		{Status: "bogus"},
		{Priority: "bogus"},
		{OwnerTeam: "missing"},
		{Kind: "issue"},
		{DateFrom: "2026-01-01"},
		{Limit: 201},
		{Offset: -1},
	} {
		if _, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "board", tc); model.Code(err) != "invalid_view_filter" {
			t.Fatalf("repo board filter %+v code = %q, want invalid_view_filter", tc, model.Code(err))
		}
	}

	table, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "table", service.ProjectViewFilter{Limit: 1, Offset: 1})
	if err != nil || table.Total != 3 || len(table.Rows) != 1 || table.Rows[0].RepoSlug != "part-b" ||
		table.GroupField != "" || table.Summary.Repositories != 3 {
		t.Fatalf("repo table pagination = %+v err=%v", table, err)
	}
	roadmap, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "roadmap", service.ProjectViewFilter{})
	if err != nil || roadmap.DateField != "target_date" || roadmap.Total != 2 || len(roadmap.Items) != 2 ||
		roadmap.Items[0].RepoSlug != "part-b" || roadmap.Items[1].RepoSlug != "part-a" {
		t.Fatalf("repo roadmap = %+v err=%v", roadmap, err)
	}
	if filtered, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "roadmap", service.ProjectViewFilter{DateFrom: "2026-02-01"}); err != nil || filtered.Total != 1 || filtered.Items[0].RepoSlug != "part-a" {
		t.Fatalf("repo roadmap date_from = %+v err=%v", filtered, err)
	}
	if filtered, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "roadmap", service.ProjectViewFilter{DateTo: "2026-01-31"}); err != nil || filtered.Total != 1 || filtered.Items[0].RepoSlug != "part-b" {
		t.Fatalf("repo roadmap date_to = %+v err=%v", filtered, err)
	}
	if _, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "roadmap", service.ProjectViewFilter{DateFrom: "2026-02-01", DateTo: "2026-01-01"}); model.Code(err) != "invalid_view_filter" {
		t.Fatalf("roadmap inverted dates code = %q", model.Code(err))
	}
	if _, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "roadmap", service.ProjectViewFilter{DateFrom: "not-a-date"}); model.Code(err) != "invalid_view_filter" {
		t.Fatalf("roadmap invalid date code = %q", model.Code(err))
	}

	// Repo RBAC/visibility: product-team bob excludes hidden in-revision part-b; outsider forbidden.
	bobRepoBoard, err := fx.service.GetProjectView(ctx, bob, "portfolio", "repo", "board", service.ProjectViewFilter{})
	if err != nil || bobRepoBoard.Total != 2 {
		t.Fatalf("bob repo board = %+v err=%v", bobRepoBoard, err)
	}
	for _, column := range bobRepoBoard.Columns {
		for _, item := range column.Items {
			if item.RepoSlug == "part-b" || item.RepoSlug == ".parametron" {
				t.Fatalf("bob saw hidden/config repo: %+v", item)
			}
		}
	}
	if bobFiltered, err := fx.service.GetProjectView(ctx, bob, "portfolio", "repo", "table", service.ProjectViewFilter{RepoID: repoB.ID}); err != nil || bobFiltered.Total != 0 || len(bobFiltered.Rows) != 0 {
		t.Fatalf("bob repo_id hidden filter = %+v err=%v", bobFiltered, err)
	}
	if _, err := fx.service.GetProjectView(ctx, dave, "portfolio", "repo", "board", service.ProjectViewFilter{}); model.Code(err) != "forbidden" {
		t.Fatalf("dave repo view code = %q", model.Code(err))
	}
	if _, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "board", service.ProjectViewFilter{RepoID: 99999}); model.Code(err) != "invalid_view_filter" {
		t.Fatalf("unknown repo_id code = %q", model.Code(err))
	}
	if aliceBoard, err := fx.service.GetProjectView(ctx, alice, "portfolio", "repo", "table", service.ProjectViewFilter{}); err != nil || aliceBoard.Total != 3 {
		t.Fatalf("alice repo table sees all non-config repos = %+v err=%v", aliceBoard, err)
	}

	// ---- Engineering work-item views ----
	workBoard, err := fx.service.GetProjectView(ctx, owner, "portfolio", "work-items", "board", service.ProjectViewFilter{})
	if err != nil {
		t.Fatalf("work-items board: %v", err)
	}
	if workBoard.Level != "work-items" || workBoard.GroupField != "card_status" || workBoard.Total != 4 ||
		len(workBoard.Columns) != 4 || workBoard.Fields[0].Key != "card_status" || workBoard.Summary.WorkItems != 4 {
		t.Fatalf("unexpected work board: %+v", workBoard)
	}
	// Columns: backlog (issue2 + issue3) = 2, in-progress 0, in-review issue1=1, done PR=1.
	if workBoard.Columns[0].Count != 2 || workBoard.Columns[1].Count != 0 || workBoard.Columns[2].Count != 1 || workBoard.Columns[3].Count != 1 {
		t.Fatalf("work board column counts = %+v", workBoard.Columns)
	}
	if *workBoard.Columns[0].Items[0].Number != issue2.Number || workBoard.Columns[0].Items[0].RepoSlug != "part-a" ||
		workBoard.Columns[0].Items[1].RepoSlug != "part-b" || *workBoard.Columns[2].Items[0].Number != issue1.Number ||
		*workBoard.Columns[3].Items[0].Number != pr.Number || workBoard.Columns[3].Items[0].Kind != "pr" ||
		workBoard.Columns[3].Items[0].ReviewState != "commented" || workBoard.Columns[3].Items[0].Live.ReviewsCount != 1 ||
		workBoard.Columns[3].Items[0].Live.HeadSHA == "" {
		t.Fatalf("unexpected work board ordering/review state: %+v", workBoard.Columns)
	}
	if workBoard.Summary.OpenPullRequests != 1 || workBoard.Summary.ActiveLocks != 1 || workBoard.Summary.OpenWorkItems != 3 {
		t.Fatalf("work board summary = %+v", workBoard.Summary)
	}
	// Filters.
	for _, tc := range []struct {
		filter service.ProjectViewFilter
		want   int
	}{
		{service.ProjectViewFilter{Kind: "issue"}, 3},
		{service.ProjectViewFilter{Kind: "pr"}, 1},
		{service.ProjectViewFilter{State: "closed"}, 1},
		{service.ProjectViewFilter{IssueType: "defect"}, 2},
		{service.ProjectViewFilter{CardStatus: "done"}, 1},
		{service.ProjectViewFilter{Priority: "high"}, 2},
		{service.ProjectViewFilter{Assignee: "alice"}, 2},
		{service.ProjectViewFilter{OwnerTeam: "mechanical"}, 3},
		{service.ProjectViewFilter{Label: "bug"}, 2},
		{service.ProjectViewFilter{RepoID: repoA.ID}, 3},
		{service.ProjectViewFilter{RepoID: repoB.ID}, 1},
	} {
		result, err := fx.service.GetProjectView(ctx, owner, "portfolio", "work-items", "table", tc.filter)
		if err != nil || result.Total != tc.want || len(result.Rows) != tc.want {
			t.Fatalf("work filter %+v total=%d rows=%d err=%v want=%d", tc.filter, result.Total, len(result.Rows), err, tc.want)
		}
	}
	for _, tc := range []service.ProjectViewFilter{
		{Kind: "bogus"}, {State: "bogus"}, {IssueType: "bogus"}, {CardStatus: "bogus"},
		{Priority: "bogus"}, {OwnerTeam: "missing"}, {Assignee: "nobody"}, {Label: "missing"},
		{Status: "planned"}, {DateFrom: "2026-01-01"},
	} {
		if _, err := fx.service.GetProjectView(ctx, owner, "portfolio", "work-items", "table", tc); model.Code(err) != "invalid_view_filter" {
			t.Fatalf("work invalid filter %+v code = %q", tc, model.Code(err))
		}
	}
	// Table deterministic order/pagination: [part-a #1, #2, #3(pr), part-b #1].
	workTable, err := fx.service.GetProjectView(ctx, owner, "portfolio", "work-items", "table", service.ProjectViewFilter{Limit: 2, Offset: 1})
	if err != nil || workTable.Total != 4 || len(workTable.Rows) != 2 ||
		*workTable.Rows[0].Number != issue2.Number || workTable.Rows[0].RepoSlug != "part-a" ||
		workTable.Rows[1].Kind != "pr" || *workTable.Rows[1].Number != pr.Number {
		t.Fatalf("work table pagination = %+v err=%v", workTable, err)
	}
	// Roadmap: due_date items sorted date asc; PR without due date excluded.
	workRoadmap, err := fx.service.GetProjectView(ctx, owner, "portfolio", "work-items", "roadmap", service.ProjectViewFilter{})
	if err != nil || workRoadmap.DateField != "due_date" || workRoadmap.Total != 3 || len(workRoadmap.Items) != 3 ||
		*workRoadmap.Items[0].Number != issue2.Number || *workRoadmap.Items[1].Number != issue1.Number ||
		*workRoadmap.Items[2].Number != issue3.Number {
		t.Fatalf("work roadmap = %+v err=%v", workRoadmap, err)
	}
	if filtered, err := fx.service.GetProjectView(ctx, owner, "portfolio", "work-items", "roadmap", service.ProjectViewFilter{DateFrom: "2026-02-15", DateTo: "2026-03-15"}); err != nil || filtered.Total != 1 || *filtered.Items[0].Number != issue1.Number {
		t.Fatalf("work roadmap date range = %+v err=%v", filtered, err)
	}
	// RBAC/visibility on work-items: bob excludes part-b issue3; dave forbidden; invalid view/level errors.
	bobItems, err := fx.service.GetProjectView(ctx, bob, "portfolio", "work-items", "table", service.ProjectViewFilter{})
	if err != nil || bobItems.Total != 3 {
		t.Fatalf("bob work table = %+v err=%v", bobItems, err)
	}
	for _, row := range bobItems.Rows {
		if row.RepoSlug == "part-b" {
			t.Fatalf("bob saw hidden repo work item: %+v", row)
		}
	}
	_ = issue3
	if bobHidden, err := fx.service.GetProjectView(ctx, bob, "portfolio", "work-items", "table", service.ProjectViewFilter{RepoID: repoB.ID}); err != nil || bobHidden.Total != 0 {
		t.Fatalf("bob hidden repo_id work filter = %+v err=%v", bobHidden, err)
	}
	if _, err := fx.service.GetProjectView(ctx, dave, "portfolio", "work-items", "table", service.ProjectViewFilter{}); model.Code(err) != "forbidden" {
		t.Fatalf("dave work view code = %q", model.Code(err))
	}
	if aliceItems, err := fx.service.GetProjectView(ctx, alice, "portfolio", "work-items", "table", service.ProjectViewFilter{}); err != nil || aliceItems.Total != 4 {
		t.Fatalf("alice work table should see all non-config repos = %+v err=%v", aliceItems, err)
	}
	if _, err := fx.service.GetProjectView(ctx, owner, "portfolio", "repo", "bogus", service.ProjectViewFilter{}); model.Code(err) != "invalid_view" {
		t.Fatalf("invalid view code = %q", model.Code(err))
	}
	if _, err := fx.service.GetProjectView(ctx, owner, "portfolio", "bogus", "board", service.ProjectViewFilter{}); model.Code(err) != "invalid_view" {
		t.Fatalf("invalid level code = %q", model.Code(err))
	}
	mustRelease(t, fx, alice, repoA.ID, checkout.LockGroupID)
}
