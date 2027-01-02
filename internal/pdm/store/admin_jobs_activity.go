package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

// AdminJobFilter filters the newest-first admin jobs page.
type AdminJobFilter struct {
	Limit  int
	Before int64
	Status string
}

// AdminActivityFilter filters the newest-first admin activity page.
type AdminActivityFilter struct {
	Limit  int
	Before int64
	Group  string
	Search string
}

// ListAdminJobs returns a newest-first admin jobs page, all-status counts, and
// the next cursor (nil at the end). Deleted projects/repositories remain
// visible through their retained rows.
func (s *Store) ListAdminJobs(ctx context.Context, filter AdminJobFilter) ([]model.AdminJob, model.AdminJobStatusCounts, *int64, error) {
	counts, err := s.adminJobStatusCounts(ctx)
	if err != nil {
		return nil, model.AdminJobStatusCounts{}, nil, err
	}
	where := []string{"1 = 1"}
	args := []any{}
	if filter.Status != "" {
		where = append(where, "j.status = ?")
		args = append(args, filter.Status)
	}
	if filter.Before > 0 {
		where = append(where, "j.id < ?")
		args = append(args, filter.Before)
	}
	query := `SELECT j.id, j.status, j.workflow_name, j.commit_sha, j.created_at, j.queued_at, j.started_at, j.finished_at,
	                 j.failure_json, j.runner_id,
	                 p.id, p.slug, p.name, p.deleted_at, p.archived_at,
	                 r.id, r.slug, r.name, r.deleted_at, r.archived_at,
	                 ru.id, ru.name
	          FROM jobs j
	          JOIN repositories r ON r.id = j.repo_id
	          JOIN projects p ON p.id = r.project_id
	          LEFT JOIN runners ru ON ru.id = j.runner_id
	          WHERE ` + strings.Join(where, " AND ") + `
	          ORDER BY j.id DESC
	          LIMIT ?`
	queryArgs := append(append([]any{}, args...), filter.Limit+1)
	rows, err := s.db.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, model.AdminJobStatusCounts{}, nil, fmt.Errorf("list admin jobs: %w", err)
	}
	defer rows.Close()
	jobs := make([]model.AdminJob, 0, filter.Limit)
	for rows.Next() {
		var job model.AdminJob
		var status string
		var failureJSON sql.NullString
		var jobRunnerID, runnerID sql.NullInt64
		var runnerName, pDeleted, pArchived, rDeleted, rArchived sql.NullString
		var startedAt, finishedAt, queuedAt sql.NullString
		if err := rows.Scan(
			&job.ID, &status, &job.WorkflowName, &job.CommitSHA, &job.CreatedAt, &queuedAt, &startedAt, &finishedAt,
			&failureJSON, &jobRunnerID,
			&job.Project.ID, &job.Project.Slug, &job.Project.Name, &pDeleted, &pArchived,
			&job.Repository.ID, &job.Repository.Slug, &job.Repository.Name, &rDeleted, &rArchived,
			&runnerID, &runnerName,
		); err != nil {
			return nil, model.AdminJobStatusCounts{}, nil, fmt.Errorf("scan admin job: %w", err)
		}
		job.Project.Deleted = pDeleted.Valid
		job.ProjectArchived = pArchived.Valid
		job.Repository.Deleted = rDeleted.Valid
		job.RepositoryArchived = rArchived.Valid
		job.Status = model.JobStatus(status)
		if queuedAt.Valid && strings.TrimSpace(queuedAt.String) != "" {
			job.QueuedAt = queuedAt.String
		} else {
			job.QueuedAt = job.CreatedAt
		}
		if startedAt.Valid {
			value := startedAt.String
			job.StartedAt = &value
		}
		if finishedAt.Valid {
			value := finishedAt.String
			job.FinishedAt = &value
		}
		if jobRunnerID.Valid && runnerName.Valid {
			job.Runner = &model.AdminJobRunnerRef{ID: jobRunnerID.Int64, Name: runnerName.String}
		}
		if failureJSON.Valid && strings.TrimSpace(failureJSON.String) != "" && failureJSON.String != "null" {
			var failure model.JobFailure
			if err := json.Unmarshal([]byte(failureJSON.String), &failure); err != nil {
				return nil, model.AdminJobStatusCounts{}, nil, fmt.Errorf("decode admin job failure: %w", err)
			}
			job.Failure = &model.AdminJobFailure{Code: failure.Code, Message: failure.Message}
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, model.AdminJobStatusCounts{}, nil, fmt.Errorf("iterate admin jobs: %w", err)
	}
	var nextBefore *int64
	if len(jobs) > filter.Limit {
		jobs = jobs[:filter.Limit]
		lastID := jobs[len(jobs)-1].ID
		nextBefore = &lastID
	}
	return jobs, counts, nextBefore, nil
}

func (s *Store) adminJobStatusCounts(ctx context.Context) (model.AdminJobStatusCounts, error) {
	var counts model.AdminJobStatusCounts
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM jobs GROUP BY status`)
	if err != nil {
		return counts, fmt.Errorf("count admin jobs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var count int64
		if err := rows.Scan(&status, &count); err != nil {
			return counts, fmt.Errorf("scan admin job count: %w", err)
		}
		switch model.JobStatus(status) {
		case model.JobQueued:
			counts.Queued = count
		case model.JobRunning:
			counts.Running = count
		case model.JobPassed:
			counts.Passed = count
		case model.JobFailed:
			counts.Failed = count
		case model.JobCanceled:
			counts.Canceled = count
		}
	}
	if err := rows.Err(); err != nil {
		return counts, fmt.Errorf("iterate admin job counts: %w", err)
	}
	return counts, nil
}

// ListAdminActivity returns the newest-first admin activity page with a nil
// next cursor at the end.
func (s *Store) ListAdminActivity(ctx context.Context, filter AdminActivityFilter) ([]model.AdminActivityEvent, *int64, error) {
	where := []string{activityTechnicalExcludedSQL}
	args := []any{}
	if filter.Before > 0 {
		where = append(where, "a.id < ?")
		args = append(args, filter.Before)
	}
	if filter.Group != "" {
		clause, clauseArgs := activityGroupWhere(filter.Group)
		where = append(where, clause)
		args = append(args, clauseArgs...)
	}
	if filter.Search != "" {
		searchClause := `(pdm_activity_matches(?, a.action, coalesce(u.username, ''), coalesce(pj.name, ''),
			coalesce(pj.slug, ''), coalesce(r.name, ''), coalesce(r.slug, '')) = 1
			OR pdm_activity_details_match(?, a.action, coalesce(a.metadata_json, '')) = 1)`
		where = append(where, searchClause)
		args = append(args, filter.Search, filter.Search)
	}
	query := `SELECT a.id, a.action, a.scope_type, a.metadata_json, a.created_at,
	                 u.id, u.username,
	                 pj.id, pj.slug, pj.name, pj.deleted_at,
	                 r.id, r.slug, r.name, r.deleted_at
	          FROM audit_events a
	          LEFT JOIN users u ON u.id = a.actor_id
	          LEFT JOIN repositories r ON a.scope_type = 'repo' AND r.id = a.scope_id
	          LEFT JOIN projects pj ON pj.id = (CASE
	                 WHEN a.scope_type = 'repo' THEN r.project_id
	                 WHEN a.scope_type = 'project' THEN a.scope_id
	                 ELSE NULL END)
	          WHERE ` + strings.Join(where, " AND ") + `
	          ORDER BY a.id DESC
	          LIMIT ?`
	queryArgs := append(append([]any{}, args...), filter.Limit+1)
	rows, err := s.db.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, nil, fmt.Errorf("list admin activity: %w", err)
	}
	defer rows.Close()
	events := make([]model.AdminActivityEvent, 0, filter.Limit)
	for rows.Next() {
		var event model.AdminActivityEvent
		var scopeType string
		var metadataJSON sql.NullString
		var actorID, projectID, repoID sql.NullInt64
		var actorName, projectSlug, projectName, repoSlug, repoName, projectDeleted, repoDeleted sql.NullString
		if err := rows.Scan(
			&event.ID, &event.Action, &scopeType, &metadataJSON, &event.At,
			&actorID, &actorName,
			&projectID, &projectSlug, &projectName, &projectDeleted,
			&repoID, &repoSlug, &repoName, &repoDeleted,
		); err != nil {
			return nil, nil, fmt.Errorf("scan admin activity: %w", err)
		}
		group := audit.ActionGroup(event.Action)
		if group == "" {
			if scopeType == "project" || scopeType == "repo" {
				group = audit.GroupProjects
			} else {
				group = audit.GroupServer
			}
		}
		event.Group = group
		if actorID.Valid {
			username := ""
			if actorName.Valid {
				username = actorName.String
			}
			event.Actor = &model.AdminActivityActor{ID: actorID.Int64, Username: username}
		}
		if projectID.Valid {
			slug, name := "", ""
			if projectSlug.Valid {
				slug = projectSlug.String
			}
			if projectName.Valid {
				name = projectName.String
			}
			event.Project = &model.AdminProjectRef{ID: projectID.Int64, Slug: slug, Name: name, Deleted: projectDeleted.Valid}
		}
		if repoID.Valid {
			slug, name := "", ""
			if repoSlug.Valid {
				slug = repoSlug.String
			}
			if repoName.Valid {
				name = repoName.String
			}
			event.Repository = &model.AdminRepositoryRef{ID: repoID.Int64, Slug: slug, Name: name, Deleted: repoDeleted.Valid}
		}
		raw := json.RawMessage(nil)
		if metadataJSON.Valid {
			raw = json.RawMessage(metadataJSON.String)
		}
		event.Details = audit.FilterActivityDetails(event.Action, raw)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate admin activity: %w", err)
	}
	var nextBefore *int64
	if len(events) > filter.Limit {
		events = events[:filter.Limit]
		lastID := events[len(events)-1].ID
		nextBefore = &lastID
	}
	return events, nextBefore, nil
}

const activityTechnicalExcludedSQL = `substr(a.action, 1, 13) != 'notification.'
	AND +a.action NOT IN ('runner.heartbeat',
		'repo.lock_renewed', 'repo.lock_heartbeat', 'repo.lock_extended')`

func activityGroupWhere(group string) (string, []any) {
	byGroup := map[string][]string{}
	all := make([]string, 0, len(audit.SortedActionNames()))
	for _, action := range audit.SortedActionNames() {
		actionGroup := audit.ActionGroup(action)
		byGroup[actionGroup] = append(byGroup[actionGroup], action)
		all = append(all, action)
	}
	placeholders := func(values []string) (string, []any) {
		if len(values) == 0 {
			return "NULL", nil
		}
		marks := make([]string, len(values))
		args := make([]any, len(values))
		for i, value := range values {
			marks[i] = "?"
			args[i] = value
		}
		return strings.Join(marks, ","), args
	}
	allMarks, allArgs := placeholders(all)
	switch group {
	case audit.GroupUsers:
		marks, args := placeholders(byGroup[audit.GroupUsers])
		return "+a.action IN (" + marks + ")", args
	case audit.GroupProjects:
		marks, args := placeholders(byGroup[audit.GroupProjects])
		clause := "(+a.action IN (" + marks + ") OR (a.scope_type IN ('project','repo') AND +a.action NOT IN (" + allMarks + ")))"
		return clause, append(args, allArgs...)
	case audit.GroupServer:
		marks, args := placeholders(byGroup[audit.GroupServer])
		clause := "(+a.action IN (" + marks + ") OR (a.scope_type NOT IN ('project','repo') AND +a.action NOT IN (" + allMarks + ")))"
		return clause, append(args, allArgs...)
	default:
		return "1 = 1", nil
	}
}
