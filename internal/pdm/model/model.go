package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Error is a deterministic domain error with a stable machine-readable code.
type Error struct {
	Code    string
	Message string
	Details map[string]any
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// NewError creates a domain error with a stable code and human-readable message.
func NewError(code, message string) *Error {
	return &Error{Code: code, Message: message}
}

// NewErrorWithDetails creates a domain error carrying structured details for
// the API error envelope.
func NewErrorWithDetails(code, message string, details map[string]any) *Error {
	return &Error{Code: code, Message: message, Details: details}
}

// Code returns the stable domain error code for err, or an empty string when
// err is not a domain error.
func Code(err error) string {
	var domainErr *Error
	if errors.As(err, &domainErr) {
		return domainErr.Code
	}
	return ""
}

var (
	ErrNotFound                    = NewError("not_found", "resource not found")
	ErrForbidden                   = NewError("forbidden", "operation is not allowed for this actor")
	ErrProjectExists               = NewError("project_exists", "project slug already exists")
	ErrRepositoryExists            = NewError("repository_exists", "repository slug already exists in project")
	ErrVisibilityExceedsProject    = NewError("visibility_exceeds_project", "repository visibility cannot be broader than project visibility")
	ErrUnsupportedLockScope        = NewError("unsupported_lock_scope", "lock scope must be one of file, dependencies, repo")
	ErrStaleBase                   = NewError("stale_base", "working copy base is stale; fetch latest state before check-in")
	ErrInvalidJobToken             = NewError("invalid_job_token", "invalid or expired job token")
	ErrInvalidJobState             = NewError("invalid_job_state", "job state transition is not allowed")
	ErrUnsupportedWorkflow         = NewError("unsupported_workflow", "only the engine workflow is supported")
	ErrConfigRepoNotFound          = NewError("config_repo_not_found", "project config repository not found")
	ErrTeamNotFound                = NewError("team_not_found", "team is not defined in project policy")
	ErrUserNotFound                = NewError("user_not_found", "user not found")
	ErrSelfLockout                 = NewError("self_lockout", "operation would leave no active policy:admin actor")
	ErrBranchNotFound              = NewError("branch_not_found", "branch not found")
	ErrBranchExists                = NewError("branch_exists", "branch already exists")
	ErrDefaultBranchProtected      = NewError("default_branch_protected", "default branch cannot be deleted")
	ErrInvalidBranchStart          = NewError("invalid_branch_start", "branch start point must resolve to an existing branch or commit")
	ErrBranchInUse                 = NewError("branch_in_use", "branch has a prepared check-in intent")
	ErrMergeInProgress             = NewError("merge_in_progress", "pull request merge is already in progress or awaiting recovery")
	ErrInvalidDependencyGraph      = NewError("invalid_dependency_graph", "dependency graph update is invalid")
	ErrDependencyGraphNotFound     = NewError("dependency_graph_not_found", "repository dependency graph not found")
	ErrInvalidTransferTarget       = NewError("invalid_transfer_target", "transfer target cannot hold repository locks")
	ErrWorkItemNotFound            = NewError("work_item_not_found", "work item not found")
	ErrInvalidIssueType            = NewError("invalid_issue_type", "issue type is not defined in project metadata schema")
	ErrInvalidWorkItemFields       = NewError("invalid_work_item_fields", "work item fields are invalid")
	ErrInvalidRelation             = NewError("invalid_relation", "work item relation is invalid")
	ErrRelationExists              = NewError("relation_exists", "work item relation already exists")
	ErrRelationNotFound            = NewError("relation_not_found", "work item relation not found")
	ErrAttachmentNotFound          = NewError("attachment_not_found", "work item attachment not found")
	ErrConfirmationRequired        = NewError("confirmation_required", "explicit confirmation is required")
	ErrConfigRepoProtected         = NewError("config_repo_protected", "config repository is protected from this lifecycle operation")
	ErrProjectArchived             = NewError("project_archived", "project is archived and read-only")
	ErrRepositoryArchived          = NewError("repository_archived", "repository is archived and read-only")
	ErrRelationCycle               = NewError("relation_cycle", "work item relation would create a cycle")
	ErrInvalidWorkItemState        = NewError("invalid_work_item_state", "work item state transition is not allowed")
	ErrInvalidComment              = NewError("invalid_comment", "comment is invalid")
	ErrInvalidPullRequest          = NewError("invalid_pull_request", "pull request operation is invalid")
	ErrInvalidReview               = NewError("invalid_review", "review is invalid")
	ErrSelfReviewNotAllowed        = NewError("self_review_not_allowed", "pull request author cannot approve their own pull request")
	ErrMergeConflict               = NewError("merge_conflict", "merge conflict requires explicit resolution")
	ErrInvalidResolution           = NewError("invalid_resolution", "resolution must be source or target")
	ErrApprovalRequired            = NewError("approval_required", "config repository pull request requires an approved review")
	ErrConfigRepoPRRequired        = NewError("config_repo_pr_required", "config repository default branch changes require a pull request")
	ErrRecordPackageInvalid        = NewError("record_package_invalid", "record package is invalid")
	ErrQuotaExceeded               = NewError("quota_exceeded", "project storage quota exceeded")
	ErrRecordPackageConflict       = NewError("record_package_conflict", "record package conflicts with an existing package")
	ErrRecordPackageNotFound       = NewError("record_package_not_found", "record package not found")
	ErrRecordNotFound              = NewError("record_not_found", "normalized record not found")
	ErrNotAFork                    = NewError("not_a_fork", "repository is not a hard fork")
	ErrForkSourceNotFound          = NewError("fork_source_not_found", "fork source repository was not found")
	ErrForkVisibilityExceedsSource = NewError("fork_visibility_exceeds_source", "internal or public fork cannot be created from a private repository")
	ErrConfigRepoForkProhibited    = NewError("config_repo_fork_prohibited", "config repository cannot be hard forked")
	ErrSyncConflict                = NewError("sync_conflict", "repository sync conflicts require resolution")
	ErrSyncPlanStale               = NewError("sync_plan_stale", "repository sync plan is stale; create a new preview")
	ErrSyncUpToDate                = NewError("sync_up_to_date", "fork already contains the planned source changes")
	ErrSyncPlanNotPending          = NewError("sync_plan_not_pending", "sync plan is not in previewed state")
	ErrSyncConfirmationRequired    = NewError("sync_confirmation_required", "explicit confirmation is required to apply a sync plan")
	ErrSyncPlanNotFound            = NewError("sync_plan_not_found", "sync plan not found")
	ErrInvalidWebhookEndpoint      = NewError("invalid_webhook_endpoint", "notification endpoint is invalid")
	ErrWebhookEndpointExists       = NewError("webhook_endpoint_exists", "notification endpoint slug already exists")
	ErrWebhookEndpointNotFound     = NewError("webhook_endpoint_not_found", "notification endpoint not found")
	ErrInvalidJobDefinition        = NewError("invalid_job_definition", "job definition is invalid or not declared")
	ErrInvalidCapabilities         = NewError("invalid_capabilities", "runner capabilities are invalid")
	ErrInvalidCredentials          = NewError("invalid_credentials", "invalid username or password")
	ErrWrongPassword               = NewError("wrong_password", "current password is incorrect")
	ErrPasswordChangeRequired      = NewError("password_change_required", "password change is required before using this endpoint")
	ErrPasswordUnchanged           = NewError("password_unchanged", "new password must differ from the current password")
	ErrEmailNotSetUp               = NewError("email_not_set_up", "server email is not configured")
	ErrNotCheckedOut               = NewError("not_checked_out", "no checked-out locks found for this user in the repository")
	ErrInvalidUsername             = NewError("invalid_username", "username is invalid")
	ErrInvalidEmail                = NewError("invalid_email", "email is invalid")
	ErrInvalidPassword             = NewError("invalid_password", "password is invalid")
	ErrAPITokenNotFound            = NewError("api_token_not_found", "API token not found")
	ErrInvalidRunnerToken          = NewError("invalid_runner_token", "invalid or revoked runner credential")
	ErrRunnerExists                = NewError("runner_exists", "runner name already exists")
	ErrRunnerRevoked               = NewError("runner_revoked", "runner has been revoked")
	ErrInvalidJoinKey              = NewError("invalid_join_key", "join key is invalid")
	ErrJoinKeyUsed                 = NewError("join_key_used", "join key has already been used")
	ErrJoinKeyExpired              = NewError("join_key_expired", "join key has expired")
	ErrRunnerNotOnline             = NewError("runner_not_online", "runner must be online; send a heartbeat first")
	ErrRunnerCredentialNotFound    = NewError("runner_credential_not_found", "runner credential not found")
	ErrServerAccount               = NewError("server_account", "built-in server account cannot be modified")
	ErrUserDisabled                = NewError("user_disabled", "user account is disabled")
	ErrProjectCreateForbidden      = NewError("project_create_forbidden", "project creation is not allowed for this account")
)

// ConfigRepoSlug is the reserved repository slug for a project's .parametron
// configuration repository.
const ConfigRepoSlug = ".parametron"

// Visibility is the product visibility level shared by projects and repositories.
type Visibility string

const (
	VisibilityPrivate  Visibility = "private"
	VisibilityInternal Visibility = "internal"
	VisibilityPublic   Visibility = "public"
)

var usernamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
var emailPattern = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)

// ValidateUsername validates a PDM user login name.
func ValidateUsername(username string) error {
	if strings.EqualFold(username, "admin") {
		return NewError("invalid_username", "username is reserved")
	}
	if !usernamePattern.MatchString(username) {
		return NewError("invalid_username", "username must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
	}
	return nil
}

// ValidateEmail validates a conservative PDM user email reference.
func ValidateEmail(email string) error {
	if len(email) == 0 || len(email) > 254 || !emailPattern.MatchString(email) {
		return NewError("invalid_email", "email must be a valid non-empty address")
	}
	return nil
}

// ValidatePassword validates password length boundaries for local accounts.
func ValidatePassword(password string) error {
	return ValidatePasswordWithMinLength(password, 8)
}

// ValidatePasswordWithMinLength validates a local password against the
// configured minimum length (8..64) and the fixed 256-character upper bound.
func ValidatePasswordWithMinLength(password string, minLength int) error {
	if minLength < 8 {
		minLength = 8
	}
	if len(password) < minLength || len(password) > 256 {
		return NewErrorWithDetails(
			"invalid_password",
			fmt.Sprintf("password must be between %d and 256 characters", minLength),
			map[string]any{"minLength": minLength, "maxLength": 256},
		)
	}
	return nil
}

var visibilityRank = map[Visibility]int{
	VisibilityPrivate:  0,
	VisibilityInternal: 1,
	VisibilityPublic:   2,
}

// ParseVisibility parses a requested visibility value. An empty value defaults
// to private, matching the product default-visibility rule.
func ParseVisibility(value string) (Visibility, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return VisibilityPrivate, nil
	}
	visibility := Visibility(trimmed)
	if err := ValidateVisibility(visibility); err != nil {
		return "", err
	}
	return visibility, nil
}

// ValidateVisibility accepts only the supported visibility values.
func ValidateVisibility(visibility Visibility) error {
	switch visibility {
	case VisibilityPrivate, VisibilityInternal, VisibilityPublic:
		return nil
	default:
		return NewError("invalid_visibility", "visibility must be one of private, internal, public")
	}
}

// ValidateVisibilityCeiling enforces that a repository's visibility is never
// broader than its project's visibility.
func ValidateVisibilityCeiling(project, repository Visibility) error {
	if err := ValidateVisibility(project); err != nil {
		return err
	}
	if err := ValidateVisibility(repository); err != nil {
		return err
	}
	if visibilityRank[repository] > visibilityRank[project] {
		return ErrVisibilityExceedsProject
	}
	return nil
}

var slugPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

var branchNamePattern = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)

const maxBranchNameLength = 255

// ValidateBranchName validates branch names against deterministic git-safe
// rules (no control/glob characters, no leading dash or dot segments, no
// consecutive dots/slashes, no @{, no .lock suffix, and not HEAD/@).
func ValidateBranchName(name string) error {
	invalid := NewError("invalid_branch_name", "branch name is invalid")
	if name == "" || len(name) > maxBranchNameLength || name == "HEAD" || name == "@" || !branchNamePattern.MatchString(name) {
		return invalid
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") {
		return invalid
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") || strings.Contains(name, "\x7f") {
		return invalid
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "" || strings.HasPrefix(segment, ".") || strings.HasSuffix(segment, ".lock") {
			return invalid
		}
	}
	return nil
}

const maxSlugLength = 64

// ValidateSlug validates project and repository slugs.
func ValidateSlug(slug string) error {
	if slug == "" || len(slug) > maxSlugLength || !slugPattern.MatchString(slug) {
		return NewError("invalid_slug", "slug must match ^[a-z0-9]+(?:-[a-z0-9]+)*$ and be at most 64 characters")
	}
	return nil
}

// ValidateName validates human-readable project names.
func ValidateName(name string) error {
	if strings.TrimSpace(name) == "" {
		return NewError("invalid_name", "name must not be empty")
	}
	return nil
}

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidateSHA256 validates a lowercase hexadecimal SHA-256 content digest.
func ValidateSHA256(value string) error {
	if !sha256Pattern.MatchString(value) {
		return NewError("invalid_sha256", "sha256 must be 64 lowercase hexadecimal characters")
	}
	return nil
}

const maxRepoPathLength = 1024

// ValidateRepoPath validates a repository-relative POSIX file path.
func ValidateRepoPath(path string) error {
	if path == "" || len(path) > maxRepoPathLength {
		return NewError("invalid_path", "path must be a non-empty repository-relative path")
	}
	if strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return NewError("invalid_path", "path must not start or end with a slash")
	}
	for _, r := range path {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return NewError("invalid_path", "path must not contain control characters or backslashes")
		}
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return NewError("invalid_path", "path must not contain empty, '.', or '..' segments")
		}
	}
	return nil
}

const (
	// MaxAttachmentPathLength bounds WorkItem attachment paths.
	MaxAttachmentPathLength = 255
	// MaxAttachmentSizeBytes bounds one WorkItem attachment object (25 MiB).
	MaxAttachmentSizeBytes int64 = 25 << 20
)

var attachmentAllowedContentTypes = map[string]struct{}{
	"application/pdf":          {},
	"application/json":         {},
	"application/zip":          {},
	"application/gzip":         {},
	"application/step":         {},
	"application/dxf":          {},
	"application/iges":         {},
	"application/octet-stream": {},
	"model/stl":                {},
	"text/plain":               {},
	"text/markdown":            {},
	"text/csv":                 {},
	"image/png":                {},
	"image/jpeg":               {},
	"image/webp":               {},
	"image/gif":                {},
}

var attachmentDeniedExtensions = map[string]struct{}{
	".exe": {}, ".dll": {}, ".so": {}, ".dylib": {}, ".bin": {},
	".sh": {}, ".bash": {}, ".zsh": {}, ".bat": {}, ".cmd": {}, ".ps1": {},
	".js": {}, ".mjs": {}, ".cjs": {}, ".jsx": {}, ".ts": {}, ".tsx": {},
	".html": {}, ".htm": {}, ".xhtml": {}, ".svg": {}, ".php": {}, ".py": {},
	".rb": {}, ".pl": {}, ".jar": {}, ".msi": {}, ".com": {}, ".scr": {},
	".hta": {}, ".vbs": {}, ".vbe": {}, ".wsf": {}, ".wsh": {},
}

// ValidateAttachmentPath validates a bounded, safe WorkItem attachment path
// and rejects executable/active-content extensions.
func ValidateAttachmentPath(value string) error {
	if value == "" || len(value) > MaxAttachmentPathLength || strings.TrimSpace(value) != value {
		return NewError("invalid_attachment_path", "attachment path must be a non-empty path of at most 255 characters without surrounding whitespace")
	}
	if err := ValidateRepoPath(value); err != nil {
		return NewError("invalid_attachment_path", "attachment path must be a safe repository-relative POSIX path")
	}
	if strings.ContainsAny(value, "\r\n") {
		return NewError("invalid_attachment_path", "attachment path must not contain control characters")
	}
	extension := strings.ToLower(path.Ext(value))
	if _, denied := attachmentDeniedExtensions[extension]; denied {
		return NewError("invalid_attachment_path", "attachment path extension is not allowed")
	}
	return nil
}

// NormalizeAttachmentContentType strips media-type parameters, lowercases the
// canonical type/subtype, and enforces the attachment content-type allowlist.
func NormalizeAttachmentContentType(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || len(trimmed) > 255 || strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", NewError("invalid_attachment_type", "attachment content_type is required and must be a valid media type")
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return "", NewError("invalid_attachment_type", "attachment content_type must be a valid media type")
	}
	mediaType = strings.ToLower(mediaType)
	if _, allowed := attachmentAllowedContentTypes[mediaType]; !allowed {
		return "", NewError("invalid_attachment_type", "attachment content_type is not allowed")
	}
	return mediaType, nil
}

// ValidateAttachmentSize enforces positive bounded attachment object sizes.
func ValidateAttachmentSize(sizeBytes int64) error {
	if sizeBytes <= 0 {
		return NewError("invalid_attachment_size", "attachment size_bytes must be positive")
	}
	if sizeBytes > MaxAttachmentSizeBytes {
		return NewError("attachment_too_large", "attachment exceeds the maximum allowed size")
	}
	return nil
}

// ChangeAction is a check-in file change operation.
type ChangeAction string

const (
	ActionAdd    ChangeAction = "add"
	ActionModify ChangeAction = "modify"
	ActionDelete ChangeAction = "delete"
)

// ValidateChangeAction accepts only add, modify, and delete.
func ValidateChangeAction(action ChangeAction) error {
	switch action {
	case ActionAdd, ActionModify, ActionDelete:
		return nil
	default:
		return NewError("invalid_change", "change action must be one of add, modify, delete")
	}
}

// CheckinChange is one requested file change in a check-in request.
type CheckinChange struct {
	Path   string `json:"path"`
	Action string `json:"action"`
	SHA256 string `json:"sha256,omitempty"`
}

// LockConflict describes one unavailable path in a partial lock request.
type LockConflict struct {
	Path        string  `json:"path"`
	OwnerID     int64   `json:"owner_id,omitempty"`
	LockGroupID string  `json:"lock_group_id,omitempty"`
	ExpiresAt   *string `json:"expires_at,omitempty"`
}

// DependencyEdge is one parent-to-children dependency edge in the cached graph.
type DependencyEdge struct {
	Path      string   `json:"path"`
	DependsOn []string `json:"depends_on"`
}

// DependencyGraph is the cached repository reference graph for one commit.
type DependencyGraph struct {
	RepoID    int64            `json:"repo_id"`
	CommitSHA string           `json:"commit_sha"`
	Source    string           `json:"source"`
	Edges     []DependencyEdge `json:"edges"`
	UpdatedAt string           `json:"updated_at"`
}

// RepoLockPath is the wildcard path stored on a repository-scope lock row.
// It is not a valid repository path, so it cannot collide with a file lock.
const RepoLockPath = "*"

// FileLock is one active repository-global file lock row.
type FileLock struct {
	ID          int64   `json:"id"`
	RepoID      int64   `json:"repoId"`
	OwnerID     int64   `json:"ownerId"`
	LockGroupID string  `json:"lockGroupId"`
	Scope       string  `json:"scope"`
	Path        string  `json:"path"`
	ExpiresAt   *string `json:"expiresAt,omitempty"`
	CreatedAt   string  `json:"createdAt"`
}

// CheckinIntent is one write-ahead check-in intent row.
type CheckinIntent struct {
	IdempotencyKey string
	RepoID         int64
	Branch         string
	RequestHash    string
	BaseCommitSHA  string
	CommitSHA      string
	ChangesJSON    string
	Status         string
	ActorID        *int64
	Origin         string
	IPAddress      string
	CreatedAt      string
	UpdatedAt      string
}

// MergeIntent is one durable write-ahead pull-request merge record written
// before the target branch ref is updated and completed by recovery.
type MergeIntent struct {
	ID                       int64   `json:"id"`
	RepoID                   int64   `json:"repo_id"`
	WorkItemID               int64   `json:"work_item_id"`
	WorkItemNumber           int     `json:"work_item_number"`
	SourceBranch             string  `json:"source_branch"`
	TargetBranch             string  `json:"target_branch"`
	SourceHeadSHA            string  `json:"source_head_sha"`
	TargetHeadSHA            string  `json:"target_head_sha"`
	BaseHeadSHA              string  `json:"base_head_sha"`
	MergeCommitSHA           string  `json:"merge_commit_sha"`
	MergeType                string  `json:"merge_type"`
	NeedsRefUpdate           bool    `json:"needs_ref_update"`
	ConflictResolution       string  `json:"conflict_resolution"`
	ObjectsJSON              string  `json:"objects_json"`
	SolePolicyAdminException bool    `json:"sole_policy_admin_exception"`
	ActorID                  int64   `json:"actor_id"`
	Origin                   string  `json:"origin"`
	IPAddress                string  `json:"ip_address"`
	MergedAt                 string  `json:"merged_at"`
	WorkflowOutcomeJSON      string  `json:"workflow_outcome_json"`
	RepoWorkflowApplied      bool    `json:"repo_workflow_applied"`
	RepoBeforeJSON           string  `json:"repo_before_json"`
	RepoWorkingJSON          string  `json:"repo_working_json"`
	RepoRuleEventsJSON       string  `json:"repo_rule_events_json"`
	Status                   string  `json:"status"`
	PolicyCommitted          bool    `json:"policy_committed"`
	MetadataCommitted        bool    `json:"metadata_committed"`
	WorkflowApplied          bool    `json:"workflow_applied"`
	NotificationEnqueued     bool    `json:"notification_enqueued"`
	CreatedAt                string  `json:"created_at"`
	UpdatedAt                string  `json:"updated_at"`
	CompletedAt              *string `json:"completed_at,omitempty"`
}

// RunnerProtocolVersion is the runner protocol version implemented by this server.
const RunnerProtocolVersion = 1

// RunnerCheck reports the runner's self-check status.
type RunnerCheck struct {
	Status string `json:"status"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

const (
	RunnerCheckPending = "pending"
	RunnerCheckPassed  = "passed"
	RunnerCheckFailed  = "failed"

	RunnerCheckCodeFreeCADFailed      = "freecad_failed"
	RunnerCheckCodeStorageUnreachable = "storage_unreachable"
	MaxRunnerCheckDetailChars         = 500
)

// RunnerProjectRef identifies the project assigned to a runner.
type RunnerProjectRef struct {
	ID   int64  `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// RunnerScopeRef identifies a project or repository summary for a running job.
type RunnerScopeRef struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// RunnerCurrentJob summarizes the job currently executing on a runner.
type RunnerCurrentJob struct {
	ID      int64          `json:"id"`
	Project RunnerScopeRef `json:"project"`
	Repo    RunnerScopeRef `json:"repo"`
}

const (
	RunnerPhaseWaiting      = "waiting"
	RunnerPhaseJoinExpired  = "join_expired"
	RunnerPhaseOffline      = "offline"
	RunnerPhaseUpdateNeeded = "update_needed"
	RunnerPhaseChecking     = "checking"
	RunnerPhaseProblem      = "problem"
	RunnerPhaseWorking      = "working"
	RunnerPhaseReady        = "ready"
)

// Runner is one registered Parametron-Native Runner worker.
type Runner struct {
	ID              int64             `json:"id"`
	ProjectID       *int64            `json:"project_id,omitempty"`
	Name            string            `json:"name"`
	OS              string            `json:"os"`
	EngineVersion   string            `json:"engine_version"`
	Adapters        []string          `json:"adapters"`
	Capabilities    []string          `json:"capabilities,omitempty"`
	LicenseSlots    int               `json:"license_slots"`
	Status          string            `json:"status"`
	Phase           string            `json:"phase"`
	JoinedAt        *string           `json:"joined_at"`
	JoinExpiresAt   *string           `json:"join_expires_at"`
	Version         string            `json:"version"`
	CADVersion      string            `json:"cad_version"`
	Check           *RunnerCheck      `json:"check"`
	Project         *RunnerProjectRef `json:"project"`
	CurrentJob      *RunnerCurrentJob `json:"current_job"`
	LastHeartbeatAt string            `json:"last_heartbeat_at,omitempty"`
	StateChangedAt  string            `json:"state_changed_at,omitempty"`
	RevokedAt       *string           `json:"revoked_at,omitempty"`
	CreatedAt       string            `json:"created_at"`
	TokenHash       string            `json:"-"`
	JoinKeyHash     string            `json:"-"`
	JoinTokenHash   string            `json:"-"`
	Protocol        *int              `json:"-"`
	CheckRequested  bool              `json:"-"`
	// RunnerToken is populated only on legacy registration responses when a
	// new per-runner credential is issued; it is never stored in plaintext.
	RunnerToken string `json:"runner_token,omitempty"`
}

const (
	RunnerStatusOnline  = "online"
	RunnerStatusStale   = "stale"
	RunnerStatusOffline = "offline"
	RunnerStatusRevoked = "revoked"
)

// ComputeRunnerPhase derives the single Studio phase string in contract priority
// order: waiting, join_expired, offline, update_needed, checking, problem,
// working, ready. Revoked runners always report offline.
func ComputeRunnerPhase(r Runner, now time.Time) string {
	if r.Status == RunnerStatusRevoked || r.RevokedAt != nil {
		return RunnerPhaseOffline
	}
	if r.JoinExpiresAt != nil && r.JoinedAt == nil {
		if expires, err := time.Parse(time.RFC3339Nano, *r.JoinExpiresAt); err == nil && now.UTC().After(expires) {
			return RunnerPhaseJoinExpired
		}
		return RunnerPhaseWaiting
	}
	if r.Status == RunnerStatusStale || r.Status == RunnerStatusOffline {
		return RunnerPhaseOffline
	}
	if r.Protocol != nil && *r.Protocol != RunnerProtocolVersion {
		return RunnerPhaseUpdateNeeded
	}
	if r.Check != nil {
		if r.Check.Status == RunnerCheckPending {
			return RunnerPhaseChecking
		}
		if r.Check.Status == RunnerCheckFailed {
			return RunnerPhaseProblem
		}
	}
	if r.CurrentJob != nil {
		return RunnerPhaseWorking
	}
	return RunnerPhaseReady
}

// ValidateRunnerCheck validates an optional runner self-check report.
func ValidateRunnerCheck(check *RunnerCheck) error {
	if check == nil {
		return nil
	}
	switch check.Status {
	case RunnerCheckPending, RunnerCheckPassed, RunnerCheckFailed:
	default:
		return NewError("invalid_request", "check.status must be pending, passed, or failed")
	}
	switch check.Code {
	case "", RunnerCheckCodeFreeCADFailed, RunnerCheckCodeStorageUnreachable:
	default:
		return NewError("invalid_request", "check.code must be empty, freecad_failed, or storage_unreachable")
	}
	if utf8.RuneCountInString(check.Detail) > MaxRunnerCheckDetailChars {
		return NewError("invalid_request", "check.detail must be at most 500 characters")
	}
	return nil
}

// RunnerCredential is metadata for one per-runner hashed credential.
type RunnerCredential struct {
	ID         int64   `json:"id"`
	RunnerID   int64   `json:"runner_id"`
	Label      string  `json:"label,omitempty"`
	Prefix     string  `json:"prefix,omitempty"`
	CreatedAt  string  `json:"created_at"`
	ExpiresAt  *string `json:"expires_at,omitempty"`
	RevokedAt  *string `json:"revoked_at,omitempty"`
	LastUsedAt *string `json:"last_used_at,omitempty"`
}

// RunnerCredentialIssue is the one-time raw credential issue/rotation response.
type RunnerCredentialIssue struct {
	RunnerID   int64            `json:"runner_id"`
	Credential RunnerCredential `json:"credential"`
	Token      string           `json:"token"`
	TokenType  string           `json:"token_type"`
}

// RunnerEnrollment is the admin enrollment response with a one-time credential.
type RunnerEnrollment struct {
	Runner     Runner           `json:"runner"`
	Credential RunnerCredential `json:"credential"`
	Token      string           `json:"token"`
	TokenType  string           `json:"token_type"`
}

var runnerNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidateRunnerName validates a worker registration name.
func ValidateRunnerName(name string) error {
	if !runnerNamePattern.MatchString(name) {
		return NewError("invalid_runner_name", "runner name must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
	}
	return nil
}

// JobStatus is the durable job lifecycle state.
type JobStatus string

const (
	JobQueued   JobStatus = "queued"
	JobRunning  JobStatus = "running"
	JobPassed   JobStatus = "passed"
	JobFailed   JobStatus = "failed"
	JobCanceled JobStatus = "canceled"
)

// ValidateJobStatus accepts only the supported job status values.
func ValidateJobStatus(status JobStatus) error {
	switch status {
	case JobQueued, JobRunning, JobPassed, JobFailed, JobCanceled:
		return nil
	default:
		return NewError("invalid_job_status", "job status must be one of queued, running, passed, failed, canceled")
	}
}

// IsTerminalJobStatus reports whether status is a terminal job state.
func IsTerminalJobStatus(status JobStatus) bool {
	return status == JobPassed || status == JobFailed || status == JobCanceled
}

// JobFailure is explicit deterministic failure information for a job.
type JobFailure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	LogTail string `json:"log_tail,omitempty"`
}

// JobDefinition is the compiled repository-declared execution definition for
// a shell/container job (engine jobs carry only the executor marker).
type JobDefinition struct {
	Name             string            `json:"name,omitempty"`
	Executor         string            `json:"executor"`
	WorkingDirectory string            `json:"working_directory,omitempty"`
	Command          []string          `json:"command,omitempty"`
	Script           string            `json:"script,omitempty"`
	Image            string            `json:"image,omitempty"`
	Environment      map[string]string `json:"environment,omitempty"`
	Artifacts        []string          `json:"artifacts,omitempty"`
	TimeoutSeconds   int               `json:"timeout_seconds,omitempty"`
}

// Job is one scheduled execution job.
type Job struct {
	ID                    int64           `json:"id"`
	RepoID                int64           `json:"repo_id"`
	CommitSHA             string          `json:"commit_sha"`
	WorkItemID            *int64          `json:"work_item_id,omitempty"`
	TriggerEvent          string          `json:"trigger_event"`
	WorkflowName          string          `json:"workflow_name"`
	RequiredEngineVersion string          `json:"required_engine_version,omitempty"`
	RequiredAdapters      []string        `json:"required_adapters,omitempty"`
	Executor              string          `json:"executor,omitempty"`
	RequiredCapabilities  []string        `json:"required_capabilities,omitempty"`
	JobDefinition         *JobDefinition  `json:"job_definition,omitempty"`
	Status                JobStatus       `json:"status"`
	RunnerID              *int64          `json:"runner_id,omitempty"`
	NormalizedRecord      json.RawMessage `json:"normalized_record,omitempty"`
	Failure               *JobFailure     `json:"failure,omitempty"`
	ExitCode              *int            `json:"exit_code,omitempty"`
	CreatedAt             string          `json:"created_at"`
	StartedAt             *string         `json:"started_at,omitempty"`
	FinishedAt            *string         `json:"finished_at,omitempty"`
	Artifacts             []Artifact      `json:"artifacts,omitempty"`
	RecordPackageID       *int64          `json:"record_package_id,omitempty"`
	AttemptCount          int             `json:"attempt_count"`
}

// Artifact is one job-scoped stored artifact row.
type Artifact struct {
	ID          int64  `json:"id"`
	JobID       int64  `json:"job_id"`
	RepoID      int64  `json:"repo_id"`
	CommitSHA   string `json:"commit_sha"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	StorageKey  string `json:"storage_key"`
	CreatedAt   string `json:"created_at"`
}

// RecordPackageFileRef describes one uploaded package file object.
type RecordPackageFileRef struct {
	ContractPath string `json:"contract_path"`
	SHA256       string `json:"sha256"`
	SizeBytes    int64  `json:"size_bytes"`
}

// RecordPackageUpload is the record package upload portion of job completion.
type RecordPackageUpload struct {
	Manifest RecordPackageFileRef   `json:"manifest"`
	Files    []RecordPackageFileRef `json:"files"`
}

// RecordPackage is one accepted Engine record package with managed PDM context.
type RecordPackage struct {
	ID                int64                       `json:"id"`
	ProjectID         int64                       `json:"project_id"`
	RepoID            int64                       `json:"repo_id"`
	CommitSHA         string                      `json:"commit_sha"`
	JobID             int64                       `json:"job_id"`
	RunnerID          *int64                      `json:"runner_id,omitempty"`
	SchemaVersion     string                      `json:"schema_version"`
	LayoutVersion     string                      `json:"layout_version"`
	PackageKey        string                      `json:"package_key"`
	ManifestSHA256    string                      `json:"manifest_sha256"`
	Manifest          json.RawMessage             `json:"manifest,omitempty"`
	Ownership         json.RawMessage             `json:"ownership,omitempty"`
	RecordCount       int                         `json:"record_count"`
	RawEvidenceCount  int                         `json:"raw_evidence_count"`
	ArtifactFileCount int                         `json:"artifact_file_count"`
	CreatedAt         string                      `json:"created_at"`
	Records           []NormalizedRecord          `json:"records,omitempty"`
	RawEvidence       []RecordPackageRawEvidence  `json:"raw_evidence,omitempty"`
	ArtifactFiles     []RecordPackageArtifactFile `json:"artifact_files,omitempty"`
}

// NormalizedRecord is one accepted Engine-normalized record durably indexed by PDM.
type NormalizedRecord struct {
	ID                  int64                `json:"id"`
	PackageID           int64                `json:"package_id"`
	ProjectID           int64                `json:"project_id"`
	RepoID              int64                `json:"repo_id"`
	CommitSHA           string               `json:"commit_sha"`
	JobID               int64                `json:"job_id"`
	Sequence            int                  `json:"sequence"`
	Family              string               `json:"family"`
	OutcomeKey          string               `json:"outcome_key,omitempty"`
	RecordKey           string               `json:"record_key"`
	IdentityID          string               `json:"identity_id"`
	IdentityAlgorithm   string               `json:"identity_algorithm"`
	ContractPath        string               `json:"contract_path"`
	Payload             json.RawMessage      `json:"payload,omitempty"`
	PayloadSHA256       string               `json:"payload_sha256"`
	Provenance          json.RawMessage      `json:"provenance,omitempty"`
	SourceRevisionID    string               `json:"source_revision_id,omitempty"`
	PlanID              string               `json:"plan_id,omitempty"`
	PlanHash            string               `json:"plan_hash,omitempty"`
	InputKinds          []string             `json:"input_kinds,omitempty"`
	InputIdentities     []string             `json:"input_identities,omitempty"`
	VerificationOutcome string               `json:"verification_outcome,omitempty"`
	FailureClass        string               `json:"failure_class,omitempty"`
	CreatedAt           string               `json:"created_at"`
	ArtifactLinks       []RecordArtifactLink `json:"artifact_links,omitempty"`
}

// RecordArtifactLink links an artifact record to a PDM artifact payload row.
type RecordArtifactLink struct {
	RecordID    int64  `json:"record_id"`
	ArtifactID  int64  `json:"artifact_id"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
	DownloadURL string `json:"download_url,omitempty"`
}

// RecordPackageRawEvidence is one preserved opaque raw evidence file reference.
type RecordPackageRawEvidence struct {
	ID           int64  `json:"id"`
	PackageID    int64  `json:"package_id"`
	ProjectID    int64  `json:"project_id"`
	RepoID       int64  `json:"repo_id"`
	CommitSHA    string `json:"commit_sha"`
	JobID        int64  `json:"job_id"`
	ContractPath string `json:"contract_path"`
	OutcomeKey   string `json:"outcome_key,omitempty"`
	SHA256       string `json:"sha256"`
	SizeBytes    int64  `json:"size_bytes"`
	DownloadURL  string `json:"download_url,omitempty"`
	CreatedAt    string `json:"created_at"`
}

// RecordPackageArtifactFile is one packaged artifact payload file reference.
type RecordPackageArtifactFile struct {
	ID           int64  `json:"id"`
	PackageID    int64  `json:"package_id"`
	ContractPath string `json:"contract_path"`
	SHA256       string `json:"sha256"`
	SizeBytes    int64  `json:"size_bytes"`
	DownloadURL  string `json:"download_url,omitempty"`
	CreatedAt    string `json:"created_at"`
}

// WebhookEndpoint is one project-scoped external notification endpoint.
// Config is decrypted only for authorized service/API responses; encrypted
// columns are never JSON-encoded.
type WebhookEndpoint struct {
	ID              int64          `json:"id"`
	ProjectID       int64          `json:"project_id"`
	Slug            string         `json:"slug"`
	TargetType      string         `json:"target_type"`
	Config          map[string]any `json:"config,omitempty"`
	Enabled         bool           `json:"enabled"`
	HasSecret       bool           `json:"has_secret"`
	CreatedAt       string         `json:"created_at"`
	UpdatedAt       string         `json:"updated_at"`
	ConfigEncrypted string         `json:"-"`
	SecretEncrypted string         `json:"-"`
}

// NotificationDelivery is one durable external delivery attempt row.
type NotificationDelivery struct {
	ID              int64   `json:"id"`
	ProjectID       int64   `json:"project_id"`
	OutboxID        int64   `json:"outbox_id"`
	EndpointID      int64   `json:"endpoint_id"`
	RecipientUserID *int64  `json:"recipient_user_id,omitempty"`
	EventType       string  `json:"event_type"`
	RuleName        string  `json:"rule_name"`
	PayloadJSON     string  `json:"payload_json"`
	Status          string  `json:"status"`
	AttemptCount    int     `json:"attempt_count"`
	NextAttemptAt   string  `json:"next_attempt_at"`
	LastError       string  `json:"last_error,omitempty"`
	DeliveredAt     *string `json:"delivered_at,omitempty"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
}

// Notification is one in-app notification delivered to a recipient user.
type Notification struct {
	ID              int64           `json:"id"`
	ProjectID       int64           `json:"project_id"`
	RepoID          *int64          `json:"repo_id,omitempty"`
	RecipientUserID int64           `json:"recipient_user_id"`
	EventType       string          `json:"event_type"`
	ActorID         *int64          `json:"actor_id,omitempty"`
	TargetType      string          `json:"target_type"`
	TargetID        string          `json:"target_id"`
	SummaryPayload  json.RawMessage `json:"summary_payload"`
	IsRead          bool            `json:"is_read"`
	ReadAt          *string         `json:"read_at,omitempty"`
	CreatedAt       string          `json:"created_at"`
}

// NotificationOutboxItem is one durable outbox row used for debounced delivery.
type NotificationOutboxItem struct {
	ID            int64   `json:"id"`
	ProjectID     int64   `json:"project_id"`
	EventType     string  `json:"event_type"`
	DedupKey      string  `json:"dedup_key"`
	PayloadJSON   string  `json:"payload_json"`
	DebounceUntil string  `json:"debounce_until"`
	Status        string  `json:"status"`
	RetryCount    int     `json:"retry_count"`
	LastError     string  `json:"last_error,omitempty"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
	DispatchedAt  *string `json:"dispatched_at,omitempty"`
}

// NotificationOutboxObservation is one operator-visible outbox row with
// redacted payload and linked audit metadata.
type NotificationOutboxObservation struct {
	ID            int64          `json:"id"`
	ProjectID     int64          `json:"project_id"`
	EventType     string         `json:"event_type"`
	DedupKey      string         `json:"dedup_key,omitempty"`
	Status        string         `json:"status"`
	RetryCount    int            `json:"retry_count"`
	DeliveryCount int            `json:"delivery_count"`
	FailureCode   string         `json:"failure_code,omitempty"`
	LastError     string         `json:"last_error,omitempty"`
	DebounceUntil string         `json:"debounce_until"`
	DispatchedAt  *string        `json:"dispatched_at,omitempty"`
	CreatedAt     string         `json:"created_at"`
	UpdatedAt     string         `json:"updated_at"`
	Payload       map[string]any `json:"payload"`
	PayloadJSON   string         `json:"-"`
	AuditEventID  *int64         `json:"audit_event_id,omitempty"`
	AuditAction   string         `json:"audit_action,omitempty"`
}

// NotificationOutboxObservationList is a bounded outbox observability page.
type NotificationOutboxObservationList struct {
	Outbox []NotificationOutboxObservation `json:"outbox"`
	Total  int                             `json:"total"`
	Limit  int                             `json:"limit"`
	Offset int                             `json:"offset"`
}

// NotificationDeliveryObservation is one operator-visible delivery row with
// attempt/terminal/retry metadata, redacted payload/error, and audit link.
type NotificationDeliveryObservation struct {
	ID                 int64          `json:"id"`
	ProjectID          int64          `json:"project_id"`
	OutboxID           int64          `json:"outbox_id"`
	EndpointID         int64          `json:"endpoint_id"`
	EndpointSlug       string         `json:"endpoint_slug"`
	EndpointTargetType string         `json:"endpoint_target_type"`
	RecipientUserID    *int64         `json:"recipient_user_id,omitempty"`
	EventType          string         `json:"event_type"`
	RuleName           string         `json:"rule_name,omitempty"`
	Status             string         `json:"status"`
	Terminal           bool           `json:"terminal"`
	AttemptCount       int            `json:"attempt_count"`
	MaxAttempts        int            `json:"max_attempts"`
	NextAttemptAt      string         `json:"next_attempt_at"`
	FailureCode        string         `json:"failure_code,omitempty"`
	LastError          string         `json:"last_error,omitempty"`
	DeliveredAt        *string        `json:"delivered_at,omitempty"`
	CreatedAt          string         `json:"created_at"`
	UpdatedAt          string         `json:"updated_at"`
	Payload            map[string]any `json:"payload"`
	PayloadJSON        string         `json:"-"`
	AuditEventID       *int64         `json:"audit_event_id,omitempty"`
	AuditAction        string         `json:"audit_action,omitempty"`
}

// NotificationDeliveryObservationList is a bounded delivery observability page.
type NotificationDeliveryObservationList struct {
	Deliveries []NotificationDeliveryObservation `json:"deliveries"`
	Total      int                               `json:"total"`
	Limit      int                               `json:"limit"`
	Offset     int                               `json:"offset"`
}

// AuditEvent is one append-only audit event returned by the project audit API.
type AuditEvent struct {
	ID              int64           `json:"id"`
	Action          string          `json:"action"`
	ActorID         *int64          `json:"actor_id,omitempty"`
	ActorCredential string          `json:"actor_credential,omitempty"`
	ScopeType       string          `json:"scope_type"`
	ScopeID         *int64          `json:"scope_id,omitempty"`
	Origin          string          `json:"origin"`
	IPAddress       string          `json:"ip_address,omitempty"`
	Metadata        json.RawMessage `json:"metadata"`
	CreatedAt       string          `json:"created_at"`
}

// Role is a server-wide user role governing project creation ability.
type Role string

const (
	RoleAdmin   Role = "admin"
	RoleManager Role = "manager"
	RoleMember  Role = "member"
)

// ValidateRole accepts only admin, manager, or member.
func ValidateRole(role Role) error {
	switch role {
	case RoleAdmin, RoleManager, RoleMember:
		return nil
	default:
		return NewError("invalid_request", "role must be one of admin, manager, member")
	}
}

// ParseRole validates a requested role value.
func ParseRole(value string) (Role, error) {
	role := Role(value)
	if err := ValidateRole(role); err != nil {
		return "", err
	}
	return role, nil
}

// User is the persisted PDM user identity.
type User struct {
	ID              int64  `json:"id"`
	Username        string `json:"username"`
	Email           string `json:"email"`
	IsInstanceAdmin bool   `json:"isInstanceAdmin"`
	Role            Role   `json:"role"`
	Disabled        bool   `json:"disabled,omitempty"`
	CreatedAt       string `json:"createdAt"`

	MustChangePassword bool    `json:"-"`
	LastSignInAt       *string `json:"-"`
	ProjectLimit       *int64  `json:"-"`
	ProjectLimitOwn    bool    `json:"-"`
}

// AuthMe is the authenticated-user response with project creation limits.
type AuthMe struct {
	User
	CanCreateProjects  bool   `json:"can_create_projects"`
	ProjectsOwned      int64  `json:"projects_owned"`
	ProjectLimit       *int64 `json:"project_limit"`
	MustChangePassword bool   `json:"must_change_password"`
	MinPasswordLength  int    `json:"min_password_length"`
}

// AdminProjectOwner is the owner summary of an admin project view.
type AdminProjectOwner struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Disabled bool   `json:"disabled"`
}

// AdminProjectSummary is one admin project list row.
type AdminProjectSummary struct {
	ID                  int64             `json:"id"`
	Slug                string            `json:"slug"`
	Name                string            `json:"name"`
	Owner               AdminProjectOwner `json:"owner"`
	Visibility          Visibility        `json:"visibility"`
	Archived            bool              `json:"archived"`
	Repositories        int64             `json:"repositories"`
	MaxRepositories     *int64            `json:"max_repositories"`
	StorageUsedBytes    int64             `json:"storage_used_bytes"`
	StorageLimitBytes   *int64            `json:"storage_limit_bytes"`
	LastChangeAt        *string           `json:"last_change_at"`
	BlockedRepositories int64             `json:"blocked_repositories"`
}

// AdminProjectList is the admin project list response.
type AdminProjectList struct {
	Projects []AdminProjectSummary `json:"projects"`
	Total    int                   `json:"total"`
}

// AdminProjectCheckedOut is one active checked-out user on a repository.
type AdminProjectCheckedOut struct {
	UserID   int64  `json:"user_id"`
	User     string `json:"user"`
	Since    string `json:"since"`
	Disabled bool   `json:"disabled"`
}

// AdminProjectRepository is one repository row in an admin project detail.
type AdminProjectRepository struct {
	ID                       int64                    `json:"id"`
	Slug                     string                   `json:"slug"`
	Name                     string                   `json:"name"`
	SizeBytes                int64                    `json:"size_bytes"`
	Visibility               Visibility               `json:"visibility"`
	VisibilityFollowsProject bool                     `json:"visibility_follows_project"`
	MaxFileBytes             *int64                   `json:"max_file_bytes"`
	DeleteMergedBranch       bool                     `json:"delete_merged_branch"`
	Archived                 bool                     `json:"archived"`
	LastChangeAt             *string                  `json:"last_change_at"`
	CheckedOut               []AdminProjectCheckedOut `json:"checked_out"`
}

// AdminProjectDetail is the admin project detail response.
type AdminProjectDetail struct {
	AdminProjectSummary
	Approvals      int                      `json:"approvals"`
	AskAgain       bool                     `json:"ask_again"`
	RepositoryList []AdminProjectRepository `json:"repository_list"`
}

// AdminUserSummary is one admin user list/detail account summary.
type AdminUserSummary struct {
	ID                 int64   `json:"id"`
	Username           string  `json:"username"`
	Email              string  `json:"email"`
	Role               Role    `json:"role"`
	ProjectLimit       *int64  `json:"project_limit"`
	ProjectLimitSource string  `json:"project_limit_source"`
	ProjectsOwned      int64   `json:"projects_owned"`
	ProjectsCount      int64   `json:"projects_count"`
	CreatedAt          string  `json:"created_at"`
	LastSignInAt       *string `json:"last_sign_in_at"`
	Disabled           bool    `json:"disabled"`
	MustChangePassword bool    `json:"must_change_password"`
	Sessions           int64   `json:"sessions"`
	AccessTokens       int64   `json:"access_tokens"`
	ServerAccount      bool    `json:"server_account"`

	ProjectLimitRaw *int64 `json:"-"`
	ProjectLimitOwn bool   `json:"-"`
}

// AdminUserList is the admin-only user list response.
type AdminUserList struct {
	Users []AdminUserSummary `json:"users"`
	Total int                `json:"total"`
}

// AdminUserTeam is one project team membership in an admin user detail.
type AdminUserTeam struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// AdminUserProject is one project owned by or visible to the user via a team.
type AdminUserProject struct {
	ID       int64           `json:"id"`
	Slug     string          `json:"slug"`
	Name     string          `json:"name"`
	Owner    bool            `json:"owner"`
	Archived bool            `json:"archived"`
	Teams    []AdminUserTeam `json:"teams"`
}

// AdminUserCheckedOut is one repository where the user currently holds locks.
type AdminUserCheckedOut struct {
	Project    string `json:"project"`
	Repository string `json:"repository"`
	Since      string `json:"since"`
}

// AdminUserDetail is the admin-only user detail response.
type AdminUserDetail struct {
	AdminUserSummary
	Projects   []AdminUserProject    `json:"projects"`
	CheckedOut []AdminUserCheckedOut `json:"checked_out"`
}

// UserSession is the login response containing a short-lived bearer token;
// the raw token is returned only once and stored hashed at rest.
type UserSession struct {
	Token              string `json:"token"`
	TokenType          string `json:"token_type"`
	ExpiresAt          string `json:"expires_at"`
	User               User   `json:"user"`
	MustChangePassword bool   `json:"must_change_password"`
	MinPasswordLength  int    `json:"min_password_length"`
}

// MarshalJSON includes must_change_password on both the sign-in answer and its
// nested user object while keeping model.User free of password-named fields.
func (s UserSession) MarshalJSON() ([]byte, error) {
	userBytes, err := json.Marshal(s.User)
	if err != nil {
		return nil, err
	}
	userObject := map[string]any{}
	if err := json.Unmarshal(userBytes, &userObject); err != nil {
		return nil, err
	}
	userObject["must_change_password"] = s.MustChangePassword
	return json.Marshal(struct {
		Token              string         `json:"token"`
		TokenType          string         `json:"token_type"`
		ExpiresAt          string         `json:"expires_at"`
		User               map[string]any `json:"user"`
		MustChangePassword bool           `json:"must_change_password"`
		MinPasswordLength  int            `json:"min_password_length"`
	}{
		Token: s.Token, TokenType: s.TokenType, ExpiresAt: s.ExpiresAt,
		User: userObject, MustChangePassword: s.MustChangePassword, MinPasswordLength: s.MinPasswordLength,
	})
}

// AdminUserUpdateResult is the PATCH /api/v1/admin/users/{id} response.
type AdminUserUpdateResult struct {
	ID                 int64  `json:"id"`
	Role               Role   `json:"role"`
	ProjectLimit       *int64 `json:"project_limit"`
	ProjectLimitSource string `json:"project_limit_source"`
	ProjectsOwned      int64  `json:"projects_owned"`
}

// APIToken is one persisted user API token metadata record without raw or
// hashed token material.
type APIToken struct {
	ID         int64   `json:"id"`
	UserID     int64   `json:"user_id"`
	Name       string  `json:"name"`
	Prefix     string  `json:"prefix"`
	CreatedAt  string  `json:"created_at"`
	ExpiresAt  *string `json:"expires_at,omitempty"`
	RevokedAt  *string `json:"revoked_at,omitempty"`
	LastUsedAt *string `json:"last_used_at,omitempty"`
}

// IssuedAPIToken is the one-time API token creation response.
type IssuedAPIToken struct {
	Token string `json:"token"`
	APIToken
}

// BootstrapTokenResult is the one-time break-glass bootstrap rotation response.
type BootstrapTokenResult struct {
	BootstrapToken string `json:"bootstrap_token"`
	TokenType      string `json:"token_type"`
	RotatedAt      string `json:"rotated_at"`
	RotatedBy      int64  `json:"rotated_by"`
}

// BootstrapStatus reports break-glass bootstrap credential state.
type BootstrapStatus struct {
	Disabled  bool   `json:"disabled"`
	UpdatedAt string `json:"updated_at"`
}

// UserList is a bounded user administration list response.
type UserList struct {
	Users  []User `json:"users"`
	Total  int    `json:"total"`
	Limit  int    `json:"limit"`
	Offset int    `json:"offset"`
}

// ProjectUsers is a project-scoped unique user lookup response.
type ProjectUsers struct {
	ProjectSlug string `json:"project_slug"`
	Users       []User `json:"users"`
}

// OperationalMetrics is the bounded service health and queue snapshot used for
// operator metrics/readiness reporting.
type OperationalMetrics struct {
	DatabaseReady                   bool
	Projects                        int
	Repositories                    int
	LocksActive                     int
	LocksExpired                    int
	JobsQueued                      int
	JobsRunning                     int
	JobsPassed                      int
	JobsFailed                      int
	JobsCanceled                    int
	NotificationOutboxPending       int
	NotificationOutboxDispatched    int
	NotificationOutboxFailed        int
	NotificationDeliveriesPending   int
	NotificationDeliveriesDelivered int
	NotificationDeliveriesFailed    int
	PreparedCheckinIntents          int
	StorageQuotaReservations        int
	LastRestoreCompletedAt          *string
}

// Project is the top-level PDM project container.
type Project struct {
	ID                int64      `json:"id"`
	Slug              string     `json:"slug"`
	Name              string     `json:"name"`
	Description       string     `json:"description,omitempty"`
	OwnerID           int64      `json:"ownerId"`
	Visibility        Visibility `json:"visibility"`
	ConfigRepoID      int64      `json:"configRepoId,omitempty"`
	DegradedPolicy    bool       `json:"degradedPolicy"`
	StorageQuotaBytes *int64     `json:"storageQuotaBytes,omitempty"`
	ArchivedAt        *string    `json:"archivedAt,omitempty"`
	DeletedAt         *string    `json:"deletedAt,omitempty"`
	CreatedAt         string     `json:"createdAt"`

	MaxRepositories *int64 `json:"-"`
	LastChangeAt    string `json:"-"`
}

// ProjectStorageUsage reports authoritative project storage accounting.
type ProjectStorageUsage struct {
	ProjectID         int64  `json:"project_id"`
	StorageQuotaBytes *int64 `json:"storage_quota_bytes"`
	UsedBytes         int64  `json:"used_bytes"`
	ReservedBytes     int64  `json:"reserved_bytes"`
	RemainingBytes    *int64 `json:"remaining_bytes"`
}

// CompiledPolicy is the cached compiled policy snapshot for one project.
type CompiledPolicy struct {
	ProjectID       int64           `json:"projectId"`
	ConfigCommitSHA string          `json:"configCommitSha"`
	PolicyBlob      json.RawMessage `json:"policyBlob"`
	UpdatedAt       string          `json:"updatedAt"`
}

// Repository is a versioned project repository backed by a bare Git repository.
type Repository struct {
	ID                        int64      `json:"id"`
	ProjectID                 int64      `json:"projectId"`
	Slug                      string     `json:"slug"`
	Name                      string     `json:"name,omitempty"`
	Description               string     `json:"description,omitempty"`
	DefaultBranch             string     `json:"defaultBranch"`
	Visibility                Visibility `json:"visibility"`
	VisibilityFollowsProject  bool       `json:"visibility_follows_project"`
	MaxFileBytes              *int64     `json:"max_file_bytes"`
	DeleteMergedBranch        bool       `json:"delete_merged_branch"`
	IsConfigRepo              bool       `json:"isConfigRepo"`
	ForkedFromRepoID          *int64     `json:"forkedFromRepoId,omitempty"`
	ForkedFromLabel           string     `json:"forkedFromLabel,omitempty"`
	ForkedFromSHA             string     `json:"forkedFromSha,omitempty"`
	ForkedFromSourceDeletedAt *string    `json:"forkedFromSourceDeletedAt,omitempty"`
	ArchivedAt                *string    `json:"archivedAt,omitempty"`
	DeletedAt                 *string    `json:"deletedAt,omitempty"`
	CreatedAt                 string     `json:"createdAt"`

	LastChangeAt string `json:"-"`
}

// RepositoryDeleteResult reports a retained (soft-deleted) repository.
type RepositoryDeleteResult struct {
	RepoID         int64  `json:"repo_id"`
	ProjectID      int64  `json:"project_id"`
	Slug           string `json:"slug"`
	Name           string `json:"name"`
	DeletedAt      string `json:"deleted_at"`
	ForkReferences int    `json:"fork_references"`
	SyncPlans      int    `json:"sync_plans"`
	Forced         bool   `json:"forced"`
}

// ProjectDeletedRepository summarizes one repository retained by project
// deletion.
type ProjectDeletedRepository struct {
	RepoID       int64  `json:"repo_id"`
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	IsConfigRepo bool   `json:"is_config_repo"`
}

// ProjectDeleteResult reports a retained (soft-deleted) project.
type ProjectDeleteResult struct {
	ProjectID      int64                      `json:"project_id"`
	Slug           string                     `json:"slug"`
	Name           string                     `json:"name"`
	DeletedAt      string                     `json:"deleted_at"`
	Repositories   []ProjectDeletedRepository `json:"repositories"`
	ForkReferences int                        `json:"fork_references"`
	SyncPlans      int                        `json:"sync_plans"`
	Forced         bool                       `json:"forced"`
}

// SyncFileChange is one deterministic file change in a fork sync preview.
type SyncFileChange struct {
	Path      string `json:"path"`
	Action    string `json:"action"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
}

// SyncRecordPackageRef is one source record package affected by a sync plan.
type SyncRecordPackageRef struct {
	ID            int64  `json:"id"`
	CommitSHA     string `json:"commit_sha"`
	PackageKey    string `json:"package_key"`
	RecordCount   int    `json:"record_count"`
	RawCount      int    `json:"raw_evidence_count"`
	ArtifactFiles int    `json:"artifact_file_count"`
}

// RepoSyncPlan is one two-stage fork sync preview/apply record.
type RepoSyncPlan struct {
	ID              int64                  `json:"id"`
	RepoID          int64                  `json:"repo_id"`
	SourceRepoID    int64                  `json:"source_repo_id"`
	SourceBranch    string                 `json:"source_branch"`
	TargetBranch    string                 `json:"target_branch"`
	BaseSHA         string                 `json:"base_sha"`
	SourceSHA       string                 `json:"source_sha"`
	TargetSHA       string                 `json:"target_sha"`
	PlanHash        string                 `json:"plan_hash"`
	Status          string                 `json:"status"`
	Commits         []string               `json:"commits"`
	ChangedFiles    []SyncFileChange       `json:"changed_files"`
	Conflicts       []MergeConflict        `json:"conflicts"`
	RecordPackages  []SyncRecordPackageRef `json:"record_packages"`
	CreatedBy       int64                  `json:"created_by"`
	CreatedAt       string                 `json:"created_at"`
	AppliedAt       *string                `json:"applied_at,omitempty"`
	ResultBranch    string                 `json:"result_branch,omitempty"`
	ResultCommitSHA string                 `json:"result_commit_sha,omitempty"`
	SnapshotRef     string                 `json:"snapshot_ref,omitempty"`
	ResultPRNumber  *int                   `json:"result_pr_number,omitempty"`
	Resolution      string                 `json:"resolution,omitempty"`
	UpToDate        bool                   `json:"up_to_date"`
}

// ViewField is one compiled metadata field projected into a Project Manager view.
type ViewField struct {
	Key      string   `json:"key"`
	Type     string   `json:"type"`
	Required bool     `json:"required,omitempty"`
	Options  []string `json:"options,omitempty"`
	Default  any      `json:"default,omitempty"`
}

// ViewLiveSummary carries live lock/CI/PR/review summary metadata for a view item.
type ViewLiveSummary struct {
	ActiveLocks      int    `json:"active_locks"`
	OpenPullRequests int    `json:"open_pull_requests"`
	LatestJobID      *int64 `json:"latest_job_id,omitempty"`
	LatestJobStatus  string `json:"latest_job_status,omitempty"`
	ReviewsCount     int    `json:"reviews_count,omitempty"`
	ApprovedReviews  int    `json:"approved_reviews,omitempty"`
	HeadSHA          string `json:"head_sha,omitempty"`
}

// ViewSummary carries view-level deterministic counts and live aggregates.
type ViewSummary struct {
	Repositories     int `json:"repositories,omitempty"`
	WorkItems        int `json:"work_items,omitempty"`
	OpenWorkItems    int `json:"open_work_items,omitempty"`
	OpenPullRequests int `json:"open_pull_requests,omitempty"`
	ActiveLocks      int `json:"active_locks,omitempty"`
}

// ViewItem is one repository-portfolio or engineering work view card/row/item.
type ViewItem struct {
	RepoID           int64                      `json:"repo_id"`
	RepoSlug         string                     `json:"repo_slug"`
	Slug             string                     `json:"slug,omitempty"`
	Visibility       string                     `json:"visibility,omitempty"`
	DefaultBranch    string                     `json:"default_branch,omitempty"`
	ForkedFromRepoID *int64                     `json:"forked_from_repo_id,omitempty"`
	ForkedFromLabel  string                     `json:"forked_from_label,omitempty"`
	ForkedFromSHA    string                     `json:"forked_from_sha,omitempty"`
	WorkItemID       *int64                     `json:"work_item_id,omitempty"`
	Number           *int                       `json:"number,omitempty"`
	Kind             string                     `json:"kind,omitempty"`
	IssueTypeSlug    string                     `json:"issue_type_slug,omitempty"`
	Title            string                     `json:"title,omitempty"`
	State            string                     `json:"state,omitempty"`
	AuthorID         *int64                     `json:"author_id,omitempty"`
	Labels           []string                   `json:"labels,omitempty"`
	Fields           map[string]json.RawMessage `json:"fields"`
	Relations        []WorkItemRelation         `json:"relations,omitempty"`
	Reviews          []WorkItemReview           `json:"reviews,omitempty"`
	ReviewState      string                     `json:"review_state,omitempty"`
	HeadSHA          string                     `json:"head_sha,omitempty"`
	Live             ViewLiveSummary            `json:"live"`
}

// ViewColumn is one deterministic Board column.
type ViewColumn struct {
	Key   string     `json:"key"`
	Title string     `json:"title"`
	Count int        `json:"count"`
	Items []ViewItem `json:"items"`
}

// ProjectViewResponse is the unified Board/Table/Roadmap view payload.
type ProjectViewResponse struct {
	ProjectID   int64        `json:"project_id"`
	ProjectSlug string       `json:"project_slug"`
	Level       string       `json:"level"`
	View        string       `json:"view"`
	Fields      []ViewField  `json:"fields"`
	GroupField  string       `json:"group_field,omitempty"`
	DateField   string       `json:"date_field,omitempty"`
	Columns     []ViewColumn `json:"columns,omitempty"`
	Rows        []ViewItem   `json:"rows,omitempty"`
	Items       []ViewItem   `json:"items,omitempty"`
	Total       int          `json:"total"`
	Limit       int          `json:"limit"`
	Offset      int          `json:"offset"`
	Summary     ViewSummary  `json:"summary"`
}

// ProjectTeam is one project-defined team slug/name safe for listing.
type ProjectTeam struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// ProjectTeamMember is one concrete user assignment to an abstract team.
type ProjectTeamMember struct {
	ID         int64  `json:"id"`
	ProjectID  int64  `json:"projectId"`
	TeamSlug   string `json:"teamSlug"`
	UserID     int64  `json:"userId"`
	Username   string `json:"username"`
	Email      string `json:"email"`
	AssignedBy *int64 `json:"assignedBy,omitempty"`
	CreatedAt  string `json:"createdAt"`
}

// Branch is one repository branch ref with its current head commit.
type Branch struct {
	Name          string `json:"name"`
	HeadCommitSHA string `json:"head_commit_sha,omitempty"`
	Default       bool   `json:"default"`
}

// WorkItemFieldDiagnostic is one stable typed-field validation diagnostic.
type WorkItemFieldDiagnostic struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// WorkItem is one repository-scoped issue or pull request core row.
type WorkItem struct {
	ID            int64                      `json:"id"`
	RepoID        int64                      `json:"repo_id"`
	Number        int                        `json:"number"`
	Kind          string                     `json:"kind"`
	IssueTypeSlug string                     `json:"issue_type_slug,omitempty"`
	Title         string                     `json:"title"`
	Body          string                     `json:"body"`
	State         string                     `json:"state"`
	AuthorID      int64                      `json:"author_id"`
	SourceBranch  string                     `json:"source_branch,omitempty"`
	TargetBranch  string                     `json:"target_branch,omitempty"`
	HeadSHA       string                     `json:"head_sha,omitempty"`
	Labels        []string                   `json:"labels"`
	Fields        map[string]json.RawMessage `json:"fields"`
	LinkedPaths   []string                   `json:"linked_paths"`
	Attachments   []WorkItemAttachment       `json:"attachments"`
	Relations     []WorkItemRelation         `json:"relations,omitempty"`
	Reviews       []WorkItemReview           `json:"reviews,omitempty"`
	CreatedAt     string                     `json:"created_at"`
	UpdatedAt     string                     `json:"updated_at"`
	ClosedAt      *string                    `json:"closed_at,omitempty"`
	Mergeability  *PullRequestMergeability   `json:"mergeability,omitempty"`
}

// RepoTreeEntry is one read-only repository tree file or directory entry.
type RepoTreeEntry struct {
	Path      string `json:"path"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes *int64 `json:"size_bytes,omitempty"`
}

// RepoTreeResult is a deterministic paginated repository tree listing.
type RepoTreeResult struct {
	RepoID    int64           `json:"repo_id"`
	Branch    string          `json:"branch,omitempty"`
	CommitSHA string          `json:"commit_sha"`
	Path      string          `json:"path"`
	Recursive bool            `json:"recursive"`
	Entries   []RepoTreeEntry `json:"entries"`
	Total     int             `json:"total"`
	Limit     int             `json:"limit"`
	Offset    int             `json:"offset"`
}

// RepoFileMetadata is read-only metadata and a presigned download URL for one
// repository file at a commit.
type RepoFileMetadata struct {
	RepoID            int64  `json:"repo_id"`
	Branch            string `json:"branch,omitempty"`
	CommitSHA         string `json:"commit_sha"`
	Path              string `json:"path"`
	SHA256            string `json:"sha256"`
	SizeBytes         int64  `json:"size_bytes"`
	Binary            bool   `json:"binary"`
	DownloadURL       string `json:"download_url,omitempty"`
	DownloadExpiresAt string `json:"download_expires_at,omitempty"`
}

// RepoFileDownloadTarget is a fresh presigned GET target for a repository file.
type RepoFileDownloadTarget struct {
	RepoID      int64  `json:"repo_id"`
	Branch      string `json:"branch,omitempty"`
	CommitSHA   string `json:"commit_sha"`
	Path        string `json:"path"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	Binary      bool   `json:"binary"`
	DownloadURL string `json:"download_url"`
	ExpiresAt   string `json:"expires_at"`
}

// RepoCommit is read-only commit metadata with parents and author/committer
// timestamps.
type RepoCommit struct {
	SHA            string   `json:"sha"`
	TreeSHA        string   `json:"tree_sha"`
	Parents        []string `json:"parents"`
	AuthorName     string   `json:"author_name"`
	AuthorEmail    string   `json:"author_email"`
	AuthoredAt     string   `json:"authored_at"`
	CommitterName  string   `json:"committer_name"`
	CommitterEmail string   `json:"committer_email"`
	CommittedAt    string   `json:"committed_at"`
	Subject        string   `json:"subject"`
	Message        string   `json:"message"`
}

// RepoCommitList is a deterministic newest-first commit history page.
type RepoCommitList struct {
	RepoID         int64        `json:"repo_id"`
	Branch         string       `json:"branch,omitempty"`
	StartCommitSHA string       `json:"start_commit_sha"`
	Commits        []RepoCommit `json:"commits"`
	Total          int          `json:"total"`
	Limit          int          `json:"limit"`
	Offset         int          `json:"offset"`
}

// RepoChangedPath is one changed path between a base and commit with
// text/binary-aware old/new metadata.
type RepoChangedPath struct {
	Path         string `json:"path"`
	ChangeType   string `json:"change_type"`
	Binary       bool   `json:"binary"`
	OldSHA256    string `json:"old_sha256,omitempty"`
	NewSHA256    string `json:"new_sha256,omitempty"`
	OldSizeBytes int64  `json:"old_size_bytes"`
	NewSizeBytes int64  `json:"new_size_bytes"`
}

// RepoCommitChanges is a paginated changed-path listing for one commit.
type RepoCommitChanges struct {
	RepoID    int64             `json:"repo_id"`
	CommitSHA string            `json:"commit_sha"`
	BaseSHA   string            `json:"base_sha,omitempty"`
	Changes   []RepoChangedPath `json:"changes"`
	Total     int               `json:"total"`
	Limit     int               `json:"limit"`
	Offset    int               `json:"offset"`
}

// RepoFileDiff is one changed path with either a bounded unified text diff or
// a binary summary (never binary bytes).
type RepoFileDiff struct {
	Path          string `json:"path"`
	ChangeType    string `json:"change_type"`
	Binary        bool   `json:"binary"`
	OldSHA256     string `json:"old_sha256,omitempty"`
	NewSHA256     string `json:"new_sha256,omitempty"`
	OldSizeBytes  int64  `json:"old_size_bytes"`
	NewSizeBytes  int64  `json:"new_size_bytes"`
	Diff          string `json:"diff,omitempty"`
	Truncated     bool   `json:"truncated,omitempty"`
	BinarySummary string `json:"binary_summary,omitempty"`
}

// RepoDiffResult is a paginated text/binary-aware diff between two revisions.
type RepoDiffResult struct {
	RepoID    int64          `json:"repo_id"`
	CommitSHA string         `json:"commit_sha"`
	BaseSHA   string         `json:"base_sha,omitempty"`
	Files     []RepoFileDiff `json:"files"`
	Total     int            `json:"total"`
	Limit     int            `json:"limit"`
	Offset    int            `json:"offset"`
}

// WorkItemAttachment is immutable attachment metadata linked to a WorkItem,
// repository, project, and content-addressed object checksum.
type WorkItemAttachment struct {
	ID                int64  `json:"id"`
	WorkItemID        int64  `json:"work_item_id"`
	RepoID            int64  `json:"repo_id"`
	ProjectID         int64  `json:"project_id"`
	Path              string `json:"path"`
	ContentType       string `json:"content_type"`
	SizeBytes         int64  `json:"size_bytes"`
	SHA256            string `json:"sha256"`
	UploadedBy        int64  `json:"uploaded_by"`
	CreatedAt         string `json:"created_at"`
	DownloadURL       string `json:"download_url,omitempty"`
	DownloadExpiresAt string `json:"download_expires_at,omitempty"`
}

// AttachmentDownloadTarget is a presigned GET target for one attachment object.
type AttachmentDownloadTarget struct {
	AttachmentID int64  `json:"attachment_id"`
	Path         string `json:"path"`
	ContentType  string `json:"content_type"`
	SHA256       string `json:"sha256"`
	SizeBytes    int64  `json:"size_bytes"`
	DownloadURL  string `json:"download_url"`
	ExpiresAt    string `json:"expires_at"`
}

// WorkItemReview is one pull request review submission.
type WorkItemReview struct {
	ID               int64  `json:"id"`
	WorkItemID       int64  `json:"work_item_id"`
	ReviewerID       int64  `json:"reviewer_id"`
	ReviewerUsername string `json:"reviewer_username"`
	Status           string `json:"status"`
	CommitSHA        string `json:"commit_sha"`
	Body             string `json:"body,omitempty"`
	CreatedAt        string `json:"created_at"`
}

// PullRequestReviewRequest records an author ask-to-review-again action and
// the legacy changes-requested review rows dismissed by it.
type PullRequestReviewRequest struct {
	ID                            int64   `json:"id"`
	RepoID                        int64   `json:"repo_id"`
	WorkItemID                    int64   `json:"work_item_id"`
	PullRequestNumber             int     `json:"pull_request_number"`
	RequestedBy                   int64   `json:"requested_by"`
	RequestedByUsername           string  `json:"requested_by_username,omitempty"`
	SourceHead                    string  `json:"source_head"`
	DismissedReviewIDs            []int64 `json:"dismissed_review_ids"`
	DismissedCount                int     `json:"dismissed_count"`
	RemainingCurrentHeadReviewIDs []int64 `json:"remaining_current_head_review_ids"`
	CreatedAt                     string  `json:"created_at"`
}

// MergeConflict is one deterministic hybrid merge conflict entry.
type MergeConflict struct {
	Path                   string   `json:"path"`
	Kind                   string   `json:"kind"`
	Reason                 string   `json:"reason"`
	ResolvableByResolution bool     `json:"resolvable_by_resolution"`
	ResolutionOptions      []string `json:"resolution_options,omitempty"`
}

// PullRequestBlocker is one ordered mergeability blocker with a stable code
// and deterministic details.
type PullRequestBlocker struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

// PullRequestMergeability is the PDM-computed merger checklist for one open
// pull request detail response.
type PullRequestMergeability struct {
	Mergeable bool                 `json:"mergeable"`
	Blockers  []PullRequestBlocker `json:"blockers"`
}

// WorkItemRelation is one directed typed relation between work items.
type WorkItemRelation struct {
	ID           int64  `json:"id"`
	SrcItemID    int64  `json:"src_item_id"`
	DstItemID    int64  `json:"dst_item_id"`
	SrcNumber    int    `json:"src_number"`
	DstNumber    int    `json:"dst_number"`
	RelationType string `json:"relation_type"`
	CreatedAt    string `json:"created_at,omitempty"`
}

// WorkItemComment is one comment on a work item.
type WorkItemComment struct {
	ID             int64  `json:"id"`
	WorkItemID     int64  `json:"work_item_id"`
	AuthorID       int64  `json:"author_id"`
	AuthorUsername string `json:"author_username"`
	Body           string `json:"body"`
	CreatedAt      string `json:"created_at"`
}
