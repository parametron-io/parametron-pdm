package model

// Fixed scheduled task identifiers (nobody can add another task).
const (
	TaskBackup             = "backup"
	TaskRecovery           = "recovery"
	TaskNotifications      = "notifications"
	TaskCheckFiles         = "check_files"
	TaskClearNotifications = "clear_notifications"
)

// AdminTaskSchedule is the mutable schedule object returned for the three
// configurable tasks. Fixed tasks return schedule=null.
type AdminTaskSchedule struct {
	Every string `json:"every"`
	At    string `json:"at"`
	Keep  *int   `json:"keep"`
}

// AdminTaskRun is the latest completed run of one task.
type AdminTaskRun struct {
	StartedAt  string         `json:"started_at"`
	FinishedAt string         `json:"finished_at"`
	Result     string         `json:"result"`
	Error      *string        `json:"error"`
	Summary    map[string]any `json:"summary"`
}

// AdminTask is one entry of GET /api/v1/admin/tasks.
type AdminTask struct {
	ID          string             `json:"id"`
	Schedule    *AdminTaskSchedule `json:"schedule"`
	Running     bool               `json:"running"`
	LastRun     *AdminTaskRun      `json:"last_run"`
	LastSuccess *AdminTaskRun      `json:"last_success"`
	NextRunAt   *string            `json:"next_run_at"`
	Unavailable *string            `json:"unavailable"`
}

// AdminTaskList is the GET /api/v1/admin/tasks response.
type AdminTaskList struct {
	Tasks []AdminTask `json:"tasks"`
}
