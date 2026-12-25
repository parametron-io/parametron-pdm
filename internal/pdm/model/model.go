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
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// NewError creates a domain error with a stable code and human-readable message.
func NewError(code, message string) *Error {
	return &Error{Code: code, Message: message}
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
	ErrProjectExists            = NewError("project_exists", "project slug already exists")
	ErrRepositoryExists         = NewError("repository_exists", "repository slug already exists in project")
	ErrVisibilityExceedsProject = NewError("visibility_exceeds_project", "repository visibility cannot be broader than project visibility")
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
