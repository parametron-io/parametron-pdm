package service

import (
	"context"
	"strings"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

const AdminPageLimitMax = 200
const AdminActivitySearchMax = 200

// AdminJobsQuery filters the admin jobs list.
type AdminJobsQuery struct {
	Limit  int
	Before int64
	Status string
}

// AdminActivityQuery filters the admin activity list.
type AdminActivityQuery struct {
	Limit  int
	Before int64
	Group  string
	Search string
}

// ListAdminJobs returns the newest-first admin jobs page across all projects.
func (s *Service) ListAdminJobs(ctx context.Context, actor model.User, query AdminJobsQuery) (model.AdminJobList, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminJobList{}, model.ErrForbidden
	}
	limit := query.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > AdminPageLimitMax {
		return model.AdminJobList{}, model.NewError("invalid_request", "limit must be between 1 and 200")
	}
	if query.Before < 0 {
		return model.AdminJobList{}, model.NewError("invalid_request", "before must be a positive job id")
	}
	status := strings.ToLower(strings.TrimSpace(query.Status))
	if status != "" {
		if err := model.ValidateJobStatus(model.JobStatus(status)); err != nil {
			return model.AdminJobList{}, model.NewError("invalid_request", "status must be queued, running, passed, failed, or canceled")
		}
	}
	jobs, counts, nextBefore, err := s.store.ListAdminJobs(ctx, store.AdminJobFilter{
		Limit: limit, Before: query.Before, Status: status,
	})
	if err != nil {
		return model.AdminJobList{}, model.NewError("storage_failed", "list admin jobs failed")
	}
	for i := range jobs {
		blocked := jobs[i].ProjectArchived || jobs[i].RepositoryArchived || jobs[i].Project.Deleted || jobs[i].Repository.Deleted
		jobs[i].CanCancel = !blocked && (jobs[i].Status == model.JobQueued || jobs[i].Status == model.JobRunning)
		jobs[i].CanRetry = !blocked && (jobs[i].Status == model.JobFailed || jobs[i].Status == model.JobCanceled)
	}
	if jobs == nil {
		jobs = []model.AdminJob{}
	}
	return model.AdminJobList{Jobs: jobs, NextBefore: nextBefore, Counts: counts}, nil
}

// ListAdminActivity returns the newest-first admin activity page.
func (s *Service) ListAdminActivity(ctx context.Context, actor model.User, query AdminActivityQuery) (model.AdminActivityList, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminActivityList{}, model.ErrForbidden
	}
	limit := query.Limit
	if limit == 0 {
		limit = 50
	}
	if limit < 1 || limit > AdminPageLimitMax {
		return model.AdminActivityList{}, model.NewError("invalid_request", "limit must be between 1 and 200")
	}
	if query.Before < 0 {
		return model.AdminActivityList{}, model.NewError("invalid_request", "before must be a positive event id")
	}
	group := strings.ToLower(strings.TrimSpace(query.Group))
	switch group {
	case "", audit.GroupUsers, audit.GroupProjects, audit.GroupServer:
	default:
		return model.AdminActivityList{}, model.NewError("invalid_request", "group must be users, projects, or server")
	}
	search := strings.TrimSpace(query.Search)
	if len(search) > AdminActivitySearchMax || strings.ContainsAny(search, "\r\n\x00") {
		return model.AdminActivityList{}, model.NewError("invalid_request", "q is invalid")
	}
	events, nextBefore, err := s.store.ListAdminActivity(ctx, store.AdminActivityFilter{
		Limit: limit, Before: query.Before, Group: group, Search: search,
	})
	if err != nil {
		return model.AdminActivityList{}, model.NewError("storage_failed", "list admin activity failed")
	}
	if events == nil {
		events = []model.AdminActivityEvent{}
	}
	return model.AdminActivityList{Events: events, NextBefore: nextBefore}, nil
}
