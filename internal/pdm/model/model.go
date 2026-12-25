package model

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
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
	ErrNotFound                 = NewError("not_found", "resource not found")
	ErrForbidden                = NewError("forbidden", "operation is not allowed for this actor")
	ErrProjectExists            = NewError("project_exists", "project slug already exists")
	ErrRepositoryExists         = NewError("repository_exists", "repository slug already exists in project")
	ErrVisibilityExceedsProject = NewError("visibility_exceeds_project", "repository visibility cannot be broader than project visibility")
	ErrUnsupportedLockScope     = NewError("unsupported_lock_scope", "only file scope locking is supported")
	ErrStaleBase                = NewError("stale_base", "working copy base is stale; fetch latest state before check-in")
)

// Visibility is the product visibility level shared by projects and repositories.
type Visibility string

const (
	VisibilityPrivate  Visibility = "private"
	VisibilityInternal Visibility = "internal"
	VisibilityPublic   Visibility = "public"
)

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

// User is the persisted PDM user identity.
type User struct {
	ID              int64  `json:"id"`
	Username        string `json:"username"`
	Email           string `json:"email"`
	IsInstanceAdmin bool   `json:"isInstanceAdmin"`
	CreatedAt       string `json:"createdAt"`
}

// Project is the top-level PDM project container.
type Project struct {
	ID         int64      `json:"id"`
	Slug       string     `json:"slug"`
	Name       string     `json:"name"`
	OwnerID    int64      `json:"ownerId"`
	Visibility Visibility `json:"visibility"`
	CreatedAt  string     `json:"createdAt"`
}

// Repository is a versioned project repository backed by a bare Git repository.
type Repository struct {
	ID            int64      `json:"id"`
	ProjectID     int64      `json:"projectId"`
	Slug          string     `json:"slug"`
	DefaultBranch string     `json:"defaultBranch"`
	Visibility    Visibility `json:"visibility"`
	IsConfigRepo  bool       `json:"isConfigRepo"`
	CreatedAt     string     `json:"createdAt"`
}
