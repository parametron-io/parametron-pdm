package model

// AdminProjectRef is the compact project identity used by admin jobs and
// activity lists.
type AdminProjectRef struct {
	ID      int64  `json:"id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Deleted bool   `json:"deleted"`
}

// AdminRepositoryRef is the compact repository identity used by admin jobs and
// activity lists.
type AdminRepositoryRef struct {
	ID      int64  `json:"id"`
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Deleted bool   `json:"deleted"`
}

// AdminJobRunnerRef identifies the runner assigned to an admin-listed job.
type AdminJobRunnerRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// AdminJobFailure exposes the stable code and message of a failed job without
// the raw log tail.
type AdminJobFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// AdminJob is one admin-listed job across all projects and repositories.
type AdminJob struct {
	ID           int64              `json:"id"`
	Status       JobStatus          `json:"status"`
	Project      AdminProjectRef    `json:"project"`
	Repository   AdminRepositoryRef `json:"repository"`
	Runner       *AdminJobRunnerRef `json:"runner"`
	WorkflowName string             `json:"workflow_name"`
	CommitSHA    string             `json:"commit_sha"`
	CreatedAt    string             `json:"created_at"`
	QueuedAt     string             `json:"queued_at"`
	StartedAt    *string            `json:"started_at"`
	FinishedAt   *string            `json:"finished_at"`
	Failure      *AdminJobFailure   `json:"failure"`
	CanCancel    bool               `json:"can_cancel"`
	CanRetry     bool               `json:"can_retry"`

	// Internal flags used to compute can_cancel/can_retry; not serialized.
	ProjectArchived    bool `json:"-"`
	RepositoryArchived bool `json:"-"`
}

// AdminJobStatusCounts holds global per-status job counts.
type AdminJobStatusCounts struct {
	Queued   int64 `json:"queued"`
	Running  int64 `json:"running"`
	Passed   int64 `json:"passed"`
	Failed   int64 `json:"failed"`
	Canceled int64 `json:"canceled"`
}

// AdminJobList is the admin jobs page.
type AdminJobList struct {
	Jobs       []AdminJob           `json:"jobs"`
	NextBefore *int64               `json:"next_before"`
	Counts     AdminJobStatusCounts `json:"counts"`
}

// AdminActivityActor is the acting user, or nil when the server acted itself.
type AdminActivityActor struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

// AdminActivityEvent is one normalized, read-only admin activity entry.
type AdminActivityEvent struct {
	ID         int64               `json:"id"`
	At         string              `json:"at"`
	Action     string              `json:"action"`
	Group      string              `json:"group"`
	Actor      *AdminActivityActor `json:"actor"`
	Project    *AdminProjectRef    `json:"project"`
	Repository *AdminRepositoryRef `json:"repository"`
	Details    map[string]any      `json:"details"`
}

// AdminActivityList is the admin activity page.
type AdminActivityList struct {
	Events     []AdminActivityEvent `json:"events"`
	NextBefore *int64               `json:"next_before"`
}
