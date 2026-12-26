package service

import (
	"context"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/store"
)

// ProjectViewFilter carries validated view filters and pagination.
type ProjectViewFilter struct {
	Limit      int
	Offset     int
	Status     string
	Priority   string
	OwnerTeam  string
	CardStatus string
	Assignee   string
	Label      string
	Kind       string
	State      string
	IssueType  string
	RepoID     int64
	DateFrom   string
	DateTo     string
}

func viewFieldSchema(fields []policypkg.FieldSchema, key string) (policypkg.FieldSchema, bool) {
	for _, field := range fields {
		if field.Key == key {
			return field, true
		}
	}
	return policypkg.FieldSchema{}, false
}

func projectionViewFields(fields []policypkg.FieldSchema) []model.ViewField {
	out := make([]model.ViewField, 0, len(fields))
	for _, field := range fields {
		entry := model.ViewField{Key: field.Key, Type: field.Type, Required: field.Required, Default: field.Default}
		if len(field.Options) > 0 {
			entry.Options = append([]string{}, field.Options...)
		}
		out = append(out, entry)
	}
	return out
}

func validateSingleSelectFilter(fields []policypkg.FieldSchema, key, value string) error {
	if value == "" {
		return nil
	}
	field, ok := viewFieldSchema(fields, key)
	if !ok || field.Type != "single-select" {
		return model.NewErrorWithDetails("invalid_view_filter", "filter field is not a single-select metadata field", map[string]any{"filter": key, "value": value})
	}
	for _, option := range field.Options {
		if option == value {
			return nil
		}
	}
	return model.NewErrorWithDetails("invalid_view_filter", "filter value is not an allowed option", map[string]any{"filter": key, "value": value})
}

func validateTeamFilter(fields []policypkg.FieldSchema, key, value string, compiled policypkg.CompiledPolicy) error {
	if value == "" {
		return nil
	}
	field, ok := viewFieldSchema(fields, key)
	if !ok || field.Type != "team" {
		return model.NewErrorWithDetails("invalid_view_filter", "filter field is not a team metadata field", map[string]any{"filter": key, "value": value})
	}
	for _, team := range compiled.RBAC.Teams {
		if team.Slug == value {
			return nil
		}
	}
	return model.NewErrorWithDetails("invalid_view_filter", "filter value is not a compiled team", map[string]any{"filter": key, "value": value})
}

func validateViewDate(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, model.NewErrorWithDetails("invalid_view_filter", "date filter must be YYYY-MM-DD", map[string]any{"value": value})
	}
	return parsed, nil
}

// GetProjectView builds a deterministic Board, Table, or Roadmap read model for
// either the repository-portfolio level or the engineering work-item level.
func (s *Service) GetProjectView(ctx context.Context, actor model.User, projectSlug, level, view string, filter ProjectViewFilter) (model.ProjectViewResponse, error) {
	level = strings.TrimSpace(level)
	view = strings.TrimSpace(view)
	if level != "repo" && level != "work-items" {
		return model.ProjectViewResponse{}, model.NewErrorWithDetails("invalid_view", "view level must be repo or work-items", map[string]any{"level": level})
	}
	if view != "board" && view != "table" && view != "roadmap" {
		return model.ProjectViewResponse{}, model.NewErrorWithDetails("invalid_view", "view must be board, table, or roadmap", map[string]any{"view": view})
	}
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return model.ProjectViewResponse{}, err
	}
	if !access.Visible || !access.allows(PermissionRepoRead) {
		return model.ProjectViewResponse{}, model.ErrForbidden
	}
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		return model.ProjectViewResponse{}, wrapPolicyStorageError(err)
	}
	if filter.Limit < 0 || filter.Offset < 0 || filter.Limit > 200 {
		return model.ProjectViewResponse{}, model.NewError("invalid_view_filter", "limit must be 0..200 and offset must be non-negative")
	}
	limit := filter.Limit
	if limit == 0 {
		limit = 50
	}
	offset := filter.Offset
	dateFrom, err := validateViewDate(strings.TrimSpace(filter.DateFrom))
	if err != nil {
		return model.ProjectViewResponse{}, err
	}
	dateTo, err := validateViewDate(strings.TrimSpace(filter.DateTo))
	if err != nil {
		return model.ProjectViewResponse{}, err
	}
	if !dateFrom.IsZero() && !dateTo.IsZero() && dateFrom.After(dateTo) {
		return model.ProjectViewResponse{}, model.NewError("invalid_view_filter", "date_from must not be after date_to")
	}
	if view != "roadmap" && (strings.TrimSpace(filter.DateFrom) != "" || strings.TrimSpace(filter.DateTo) != "") {
		return model.ProjectViewResponse{}, model.NewError("invalid_view_filter", "date filters are only valid for roadmap views")
	}
	var fields []model.ViewField
	if level == "repo" {
		fields = projectionViewFields(compiled.Metadata.Repo.Fields)
		if strings.TrimSpace(filter.Kind) != "" || strings.TrimSpace(filter.State) != "" || strings.TrimSpace(filter.IssueType) != "" ||
			strings.TrimSpace(filter.CardStatus) != "" || strings.TrimSpace(filter.Assignee) != "" || strings.TrimSpace(filter.Label) != "" {
			return model.ProjectViewResponse{}, model.NewError("invalid_view_filter", "work-item filters are not valid for repository portfolio views")
		}
		if err := validateSingleSelectFilter(compiled.Metadata.Repo.Fields, "status", strings.TrimSpace(filter.Status)); err != nil {
			return model.ProjectViewResponse{}, err
		}
		if err := validateSingleSelectFilter(compiled.Metadata.Repo.Fields, "priority", strings.TrimSpace(filter.Priority)); err != nil {
			return model.ProjectViewResponse{}, err
		}
		if err := validateTeamFilter(compiled.Metadata.Repo.Fields, "owner_team", strings.TrimSpace(filter.OwnerTeam), compiled); err != nil {
			return model.ProjectViewResponse{}, err
		}
	} else {
		fields = projectionViewFields(compiled.Metadata.WorkItems.Fields)
		if strings.TrimSpace(filter.Status) != "" {
			return model.ProjectViewResponse{}, model.NewError("invalid_view_filter", "status is not a work-item view filter; use state")
		}
		if strings.TrimSpace(filter.Kind) != "" && filter.Kind != "issue" && filter.Kind != "pr" {
			return model.ProjectViewResponse{}, model.NewError("invalid_view_filter", "kind filter must be issue or pr")
		}
		if strings.TrimSpace(filter.State) != "" && filter.State != "open" && filter.State != "closed" && filter.State != "released" {
			return model.ProjectViewResponse{}, model.NewError("invalid_view_filter", "state filter must be open, closed, or released")
		}
		if issueType := strings.TrimSpace(filter.IssueType); issueType != "" {
			if _, ok := compiledIssueType(compiled, issueType); !ok {
				return model.ProjectViewResponse{}, model.NewErrorWithDetails("invalid_view_filter", "issue_type filter is not defined by compiled metadata", map[string]any{"issue_type": issueType})
			}
		}
		if err := validateSingleSelectFilter(compiled.Metadata.WorkItems.Fields, "card_status", strings.TrimSpace(filter.CardStatus)); err != nil {
			return model.ProjectViewResponse{}, err
		}
		if err := validateSingleSelectFilter(compiled.Metadata.WorkItems.Fields, "priority", strings.TrimSpace(filter.Priority)); err != nil {
			return model.ProjectViewResponse{}, err
		}
		if err := validateTeamFilter(compiled.Metadata.WorkItems.Fields, "owner_team", strings.TrimSpace(filter.OwnerTeam), compiled); err != nil {
			return model.ProjectViewResponse{}, err
		}
		if assignee := strings.TrimSpace(filter.Assignee); assignee != "" {
			field, ok := viewFieldSchema(compiled.Metadata.WorkItems.Fields, "assignee")
			if !ok || field.Type != "user" {
				return model.ProjectViewResponse{}, model.NewError("invalid_view_filter", "assignee is not a compiled user field")
			}
			if _, err := s.store.GetUserByUsername(ctx, assignee); err != nil {
				if model.Code(err) == "user_not_found" || model.Code(err) == "not_found" {
					return model.ProjectViewResponse{}, model.NewErrorWithDetails("invalid_view_filter", "assignee user does not exist", map[string]any{"assignee": assignee})
				}
				return model.ProjectViewResponse{}, model.NewError("storage_failed", "load assignee failed")
			}
		}
		if label := strings.TrimSpace(filter.Label); label != "" {
			found := false
			for _, compiledLabel := range compiled.Metadata.WorkItems.Labels {
				if compiledLabel == label {
					found = true
					break
				}
			}
			if !found {
				return model.ProjectViewResponse{}, model.NewErrorWithDetails("invalid_view_filter", "label filter is not defined by compiled metadata", map[string]any{"label": label})
			}
		}
	}

	allRepositories, err := s.store.ListRepositories(ctx, projectSlug)
	if err != nil {
		return model.ProjectViewResponse{}, model.NewError("storage_failed", "list project repositories failed")
	}
	visibleRepos := make([]model.Repository, 0, len(allRepositories))
	visibleDecisions := map[int64]repoAccessDecision{}
	repoFound := false
	for _, repo := range allRepositories {
		if filter.RepoID > 0 && repo.ID == filter.RepoID {
			repoFound = true
		}
		if repo.IsConfigRepo {
			continue
		}
		if access.Archived || repo.ArchivedAt != nil {
			continue
		}
		decision, err := s.evaluateRepoAccessWithAccess(ctx, actor, repo, access)
		if err != nil {
			return model.ProjectViewResponse{}, err
		}
		if !decision.Visible || !decision.ReadAllowed {
			continue
		}
		if level == "work-items" && !decision.allows(PermissionWorkItemsRead) {
			continue
		}
		if filter.RepoID > 0 && repo.ID != filter.RepoID {
			continue
		}
		visibleRepos = append(visibleRepos, repo)
		visibleDecisions[repo.ID] = decision
	}
	if filter.RepoID > 0 && !repoFound {
		return model.ProjectViewResponse{}, model.NewErrorWithDetails("invalid_view_filter", "repo_id does not belong to the project", map[string]any{"repo_id": filter.RepoID})
	}
	_ = visibleDecisions
	repoIDs := make([]int64, 0, len(visibleRepos))
	for _, repo := range visibleRepos {
		repoIDs = append(repoIDs, repo.ID)
	}
	liveSummaries, err := s.store.GetRepoLiveSummaries(ctx, repoIDs, time.Now().UTC())
	if err != nil {
		return model.ProjectViewResponse{}, model.NewError("storage_failed", "load live view summaries failed")
	}

	items := make([]model.ViewItem, 0)
	if level == "repo" {
		for _, repo := range visibleRepos {
			stored, err := s.store.GetRepoMetadataValues(ctx, repo.ID)
			if err != nil {
				return model.ProjectViewResponse{}, model.NewError("storage_failed", "load repository metadata for view failed")
			}
			effective := s.effectiveRepoMetadata(compiled, stored)
			if status := strings.TrimSpace(filter.Status); status != "" && rawStringValue(effective["status"]) != status {
				continue
			}
			if priority := strings.TrimSpace(filter.Priority); priority != "" && rawStringValue(effective["priority"]) != priority {
				continue
			}
			if ownerTeam := strings.TrimSpace(filter.OwnerTeam); ownerTeam != "" && rawStringValue(effective["owner_team"]) != ownerTeam {
				continue
			}
			items = append(items, model.ViewItem{
				RepoID: repo.ID, RepoSlug: repo.Slug, Slug: repo.Slug, Visibility: string(repo.Visibility),
				DefaultBranch: repo.DefaultBranch, ForkedFromRepoID: repo.ForkedFromRepoID,
				ForkedFromLabel: repo.ForkedFromLabel, ForkedFromSHA: repo.ForkedFromSHA,
				Fields: effective, Live: liveSummaries[repo.ID],
			})
		}
	} else {
		for _, repo := range visibleRepos {
			rawItems, err := s.store.ListWorkItems(ctx, repo.ID, store.WorkItemListFilter{
				Kind: strings.TrimSpace(filter.Kind), State: strings.TrimSpace(filter.State),
				IssueTypeSlug: strings.TrimSpace(filter.IssueType),
			})
			if err != nil {
				return model.ProjectViewResponse{}, model.NewError("storage_failed", "list work items for view failed")
			}
			for _, core := range rawItems {
				item, err := s.hydrateWorkItem(ctx, core)
				if err != nil {
					return model.ProjectViewResponse{}, err
				}
				if cardStatus := strings.TrimSpace(filter.CardStatus); cardStatus != "" && rawStringValue(item.Fields["card_status"]) != cardStatus {
					continue
				}
				if priority := strings.TrimSpace(filter.Priority); priority != "" && rawStringValue(item.Fields["priority"]) != priority {
					continue
				}
				if assignee := strings.TrimSpace(filter.Assignee); assignee != "" && rawStringValue(item.Fields["assignee"]) != assignee {
					continue
				}
				if ownerTeam := strings.TrimSpace(filter.OwnerTeam); ownerTeam != "" && rawStringValue(item.Fields["owner_team"]) != ownerTeam {
					continue
				}
				if label := strings.TrimSpace(filter.Label); label != "" {
					found := false
					for _, itemLabel := range item.Labels {
						if itemLabel == label {
							found = true
							break
						}
					}
					if !found {
						continue
					}
				}
				reviewState := "none"
				approvedReviews := 0
				for _, review := range item.Reviews {
					reviewState = review.Status
					if review.Status == "approved" {
						approvedReviews++
					}
				}
				live := liveSummaries[repo.ID]
				live.ReviewsCount = len(item.Reviews)
				live.ApprovedReviews = approvedReviews
				live.HeadSHA = item.HeadSHA
				itemID := item.ID
				number := item.Number
				authorID := item.AuthorID
				items = append(items, model.ViewItem{
					RepoID: repo.ID, RepoSlug: repo.Slug, WorkItemID: &itemID, Number: &number,
					Kind: item.Kind, IssueTypeSlug: item.IssueTypeSlug, Title: item.Title, State: item.State,
					AuthorID: &authorID, Labels: item.Labels, Fields: item.Fields,
					Relations: item.Relations, Reviews: item.Reviews, ReviewState: reviewState,
					HeadSHA: item.HeadSHA, Live: live,
				})
			}
		}
	}

	response := model.ProjectViewResponse{
		ProjectID: project.ID, ProjectSlug: project.Slug, Level: level, View: view,
		Fields: fields, Limit: limit, Offset: offset,
	}
	// Build summary over matching items/visible repos before pagination.
	if level == "repo" {
		response.Summary.Repositories = len(items)
		response.Summary.ActiveLocks = sumMatchingRepoLocks(items)
		response.Summary.OpenPullRequests = sumMatchingRepoPRs(items)
	} else {
		response.Summary.WorkItems = len(items)
		for _, item := range items {
			if item.State == "open" {
				response.Summary.OpenWorkItems++
			}
			if item.Kind == "pr" && item.State == "open" {
				response.Summary.OpenPullRequests++
			}
		}
		response.Summary.ActiveLocks = sumVisibleRepoLocks(visibleRepos, liveSummaries)
	}

	switch view {
	case "board":
		groupField, options := selectBoardGroupField(level, compiled)
		response.GroupField = groupField
		page := paginateViewItems(items, limit, offset)
		response.Total = len(items)
		response.Columns = buildViewBoardColumns(page, groupField, options)
	case "table":
		response.Total = len(items)
		response.Rows = paginateViewItems(items, limit, offset)
	case "roadmap":
		dateField := selectRoadmapDateField(level, compiled)
		response.DateField = dateField
		type datedItem struct {
			date string
			item model.ViewItem
		}
		dated := make([]datedItem, 0)
		for _, item := range items {
			if dateField == "" {
				continue
			}
			date := strings.TrimSpace(rawStringValue(item.Fields[dateField]))
			if date == "" {
				continue
			}
			if _, err := time.Parse("2006-01-02", date); err != nil {
				continue
			}
			if !dateFrom.IsZero() && date < dateFrom.Format("2006-01-02") {
				continue
			}
			if !dateTo.IsZero() && date > dateTo.Format("2006-01-02") {
				continue
			}
			dated = append(dated, datedItem{date: date, item: item})
		}
		sort.SliceStable(dated, func(i, j int) bool {
			if dated[i].date != dated[j].date {
				return dated[i].date < dated[j].date
			}
			return viewItemKey(dated[i].item) < viewItemKey(dated[j].item)
		})
		response.Total = len(dated)
		page := paginateDatedViewItems(dated, limit, offset)
		response.Items = make([]model.ViewItem, 0, len(page))
		for _, entry := range page {
			response.Items = append(response.Items, entry.item)
		}
	}
	return response, nil
}

func paginateViewItems(items []model.ViewItem, limit, offset int) []model.ViewItem {
	if offset >= len(items) {
		return []model.ViewItem{}
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	return append([]model.ViewItem{}, items[offset:end]...)
}

func paginateDatedViewItems[T any](items []T, limit, offset int) []T {
	if offset >= len(items) {
		return []T{}
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	return append([]T{}, items[offset:end]...)
}

func selectBoardGroupField(level string, compiled policypkg.CompiledPolicy) (string, []string) {
	if level == "repo" {
		if field, ok := viewFieldSchema(compiled.Metadata.Repo.Fields, "status"); ok && field.Type == "single-select" {
			return "status", append([]string{}, field.Options...)
		}
		for _, field := range compiled.Metadata.Repo.Fields {
			if field.Type == "single-select" {
				return field.Key, append([]string{}, field.Options...)
			}
		}
		return "", nil
	}
	if field, ok := viewFieldSchema(compiled.Metadata.WorkItems.Fields, "card_status"); ok && field.Type == "single-select" {
		return "card_status", append([]string{}, field.Options...)
	}
	for _, field := range compiled.Metadata.WorkItems.Fields {
		if field.Type == "single-select" {
			return field.Key, append([]string{}, field.Options...)
		}
	}
	return "state", []string{"open", "closed", "released"}
}

func selectRoadmapDateField(level string, compiled policypkg.CompiledPolicy) string {
	if level == "repo" {
		if field, ok := viewFieldSchema(compiled.Metadata.Repo.Fields, "target_date"); ok && field.Type == "date" {
			return "target_date"
		}
		for _, field := range compiled.Metadata.Repo.Fields {
			if field.Type == "date" {
				return field.Key
			}
		}
		return ""
	}
	if field, ok := viewFieldSchema(compiled.Metadata.WorkItems.Fields, "due_date"); ok && field.Type == "date" {
		return "due_date"
	}
	for _, field := range compiled.Metadata.WorkItems.Fields {
		if field.Type == "date" {
			return field.Key
		}
	}
	return ""
}

func viewItemValue(item model.ViewItem, field string) string {
	if field == "state" && item.WorkItemID != nil {
		return item.State
	}
	raw, ok := item.Fields[field]
	if !ok || len(raw) == 0 {
		return ""
	}
	return rawStringValue(raw)
}

func buildViewBoardColumns(items []model.ViewItem, groupField string, options []string) []model.ViewColumn {
	columns := make([]model.ViewColumn, 0, len(options)+1)
	index := map[string]int{}
	if groupField == "" {
		column := model.ViewColumn{Key: "", Title: "All", Items: []model.ViewItem{}}
		for _, item := range items {
			column.Items = append(column.Items, item)
		}
		column.Count = len(column.Items)
		return []model.ViewColumn{column}
	}
	for _, option := range options {
		index[option] = len(columns)
		columns = append(columns, model.ViewColumn{Key: option, Title: option, Items: []model.ViewItem{}})
	}
	unassignedIndex := -1
	for _, item := range items {
		value := viewItemValue(item, groupField)
		columnIndex, ok := index[value]
		if !ok {
			if unassignedIndex == -1 {
				unassignedIndex = len(columns)
				columns = append(columns, model.ViewColumn{Key: "unassigned", Title: "Unassigned", Items: []model.ViewItem{}})
			}
			columnIndex = unassignedIndex
		}
		columns[columnIndex].Items = append(columns[columnIndex].Items, item)
	}
	for i := range columns {
		columns[i].Count = len(columns[i].Items)
	}
	return columns
}

func viewItemKey(item model.ViewItem) string {
	if item.WorkItemID != nil && item.Number != nil {
		return item.RepoSlug + "\x00" + formatViewNumber(*item.Number)
	}
	return item.RepoSlug
}

func formatViewNumber(value int) string {
	const digits = "0123456789"
	if value == 0 {
		return "0"
	}
	negative := value < 0
	if negative {
		value = -value
	}
	buf := make([]byte, 0, 12)
	for value > 0 {
		buf = append([]byte{digits[value%10]}, buf...)
		value /= 10
	}
	if negative {
		buf = append([]byte{'-'}, buf...)
	}
	return string(buf)
}

func sumMatchingRepoLocks(items []model.ViewItem) int {
	total := 0
	for _, item := range items {
		total += item.Live.ActiveLocks
	}
	return total
}

func sumMatchingRepoPRs(items []model.ViewItem) int {
	total := 0
	for _, item := range items {
		total += item.Live.OpenPullRequests
	}
	return total
}

func sumVisibleRepoLocks(repos []model.Repository, live map[int64]model.ViewLiveSummary) int {
	total := 0
	seen := map[int64]struct{}{}
	for _, repo := range repos {
		if _, ok := seen[repo.ID]; ok {
			continue
		}
		seen[repo.ID] = struct{}{}
		total += live[repo.ID].ActiveLocks
	}
	return total
}
