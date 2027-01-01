// Package policy owns the .parametron configuration file schemas, validation
// diagnostics, default template tree, and deterministic compiled policy
// snapshot.
package policy

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"strings"
)

// APIVersion is the schema version expected in every .parametron config file.
const APIVersion = "parametron.pdm/v1"

// CompiledSchemaVersion is the version of the canonical compiled policy blob.
const CompiledSchemaVersion = "1.0"

// RequiredFiles lists configuration paths required in a .parametron repository.
var RequiredFiles = []string{
	"rbac/teams.yaml",
	"rbac/roles.yaml",
	"metadata/repo.yaml",
	"metadata/issues-pr.yaml",
	"workflows/repo-lifecycle.yaml",
	"workflows/issues-pr.yaml",
	"notifications/rules.yaml",
	"policies/lock.yaml",
	"templates/ci.yaml",
	"templates/issue/default.md",
	"templates/pr.md",
}

// Diagnostic is one stable, machine-readable validation finding.
type Diagnostic struct {
	Code    string `json:"code"`
	File    string `json:"file"`
	Path    string `json:"path"`
	Message string `json:"message"`
}

// ValidationResult is the outcome of validating a config snapshot.
type ValidationResult struct {
	Valid       bool         `json:"valid"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// TeamCatalog is the rbac/teams.yaml schema.
type TeamCatalog struct {
	APIVersion string `yaml:"apiVersion" json:"apiVersion"`
	Kind       string `yaml:"kind" json:"kind"`
	Teams      []Team `yaml:"teams" json:"teams"`
}

// Team is one abstract team template.
type Team struct {
	Slug        string `yaml:"slug" json:"slug"`
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Role        string `yaml:"role" json:"role"`
}

// RolePolicy is the rbac/roles.yaml schema.
type RolePolicy struct {
	APIVersion  string          `yaml:"apiVersion" json:"apiVersion"`
	Kind        string          `yaml:"kind" json:"kind"`
	Permissions []string        `yaml:"permissions" json:"permissions"`
	Roles       map[string]Role `yaml:"roles" json:"roles"`
}

// Role is a permission atom set.
type Role struct {
	Permissions []string `yaml:"permissions" json:"permissions"`
}

// FieldSchema is one typed metadata field definition.
type FieldSchema struct {
	Key      string   `yaml:"key" json:"key"`
	Type     string   `yaml:"type" json:"type"`
	Required bool     `yaml:"required,omitempty" json:"required,omitempty"`
	Options  []string `yaml:"options,omitempty" json:"options,omitempty"`
	Default  any      `yaml:"default,omitempty" json:"default,omitempty"`
}

// RepoMetadataSchema is the metadata/repo.yaml schema.
type RepoMetadataSchema struct {
	APIVersion string        `yaml:"apiVersion" json:"apiVersion"`
	Kind       string        `yaml:"kind" json:"kind"`
	Fields     []FieldSchema `yaml:"fields" json:"fields"`
}

// IssueType is one WorkItem issue type declaration.
type IssueType struct {
	Slug        string   `yaml:"slug" json:"slug"`
	Name        string   `yaml:"name" json:"name"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
	Fields      []string `yaml:"fields" json:"fields"`
}

// WorkItemMetadataSchema is the metadata/issues-pr.yaml schema.
type WorkItemMetadataSchema struct {
	APIVersion string        `yaml:"apiVersion" json:"apiVersion"`
	Kind       string        `yaml:"kind" json:"kind"`
	Fields     []FieldSchema `yaml:"fields" json:"fields"`
	IssueTypes []IssueType   `yaml:"issue_types" json:"issue_types"`
	Labels     []string      `yaml:"labels,omitempty" json:"labels,omitempty"`
}

// RepoWorkflow is the workflows/repo-lifecycle.yaml schema.
type RepoWorkflow struct {
	APIVersion string             `yaml:"apiVersion" json:"apiVersion"`
	Kind       string             `yaml:"kind" json:"kind"`
	Approval   *ApprovalPolicy    `yaml:"approval,omitempty" json:"approval,omitempty"`
	Rules      []RepoWorkflowRule `yaml:"rules" json:"rules"`
}

// ApprovalPolicy is the workflows/repo-lifecycle.yaml approval section schema.
// The pointer fields distinguish omitted required values from explicit zero
// values during validation; compiled policies always contain concrete values
// when the section is present.
type ApprovalPolicy struct {
	Team     string `yaml:"team" json:"team"`
	Needed   *int   `yaml:"needed" json:"needed"`
	AskAgain *bool  `yaml:"ask_again" json:"ask_again"`
}

// RepoWorkflowRule is one repository lifecycle rule.
type RepoWorkflowRule struct {
	Name    string                 `yaml:"name" json:"name"`
	Event   string                 `yaml:"event" json:"event"`
	When    *RepoWorkflowCondition `yaml:"when,omitempty" json:"when,omitempty"`
	Guards  []string               `yaml:"guards,omitempty" json:"guards,omitempty"`
	Actions []WorkflowAction       `yaml:"actions,omitempty" json:"actions,omitempty"`
}

// RepoWorkflowCondition matches a repository metadata field value.
type RepoWorkflowCondition struct {
	Field  string `yaml:"field" json:"field"`
	Equals any    `yaml:"equals" json:"equals"`
}

// IssuePRWorkflow is the workflows/issues-pr.yaml schema.
type IssuePRWorkflow struct {
	APIVersion string                `yaml:"apiVersion" json:"apiVersion"`
	Kind       string                `yaml:"kind" json:"kind"`
	Rules      []IssuePRWorkflowRule `yaml:"rules" json:"rules"`
}

// IssuePRWorkflowRule is one Issue/PR automation rule.
type IssuePRWorkflowRule struct {
	Name    string                    `yaml:"name" json:"name"`
	Event   string                    `yaml:"event" json:"event"`
	When    *IssuePRWorkflowCondition `yaml:"when,omitempty" json:"when,omitempty"`
	Guards  []string                  `yaml:"guards,omitempty" json:"guards,omitempty"`
	Actions []WorkflowAction          `yaml:"actions,omitempty" json:"actions,omitempty"`
}

// IssuePRWorkflowCondition matches WorkItem issue type or typed field value.
type IssuePRWorkflowCondition struct {
	IssueType string `yaml:"issue_type,omitempty" json:"issue_type,omitempty"`
	Field     string `yaml:"field,omitempty" json:"field,omitempty"`
	Equals    any    `yaml:"equals,omitempty" json:"equals,omitempty"`
}

// WorkflowAction is one declarative workflow action.
type WorkflowAction struct {
	Type  string   `yaml:"type" json:"type"`
	Field string   `yaml:"field,omitempty" json:"field,omitempty"`
	Value any      `yaml:"value,omitempty" json:"value,omitempty"`
	Team  string   `yaml:"team,omitempty" json:"team,omitempty"`
	Teams []string `yaml:"teams,omitempty" json:"teams,omitempty"`
}

// NotificationRules is the notifications/rules.yaml schema.
type NotificationRules struct {
	APIVersion      string             `yaml:"apiVersion" json:"apiVersion"`
	Kind            string             `yaml:"kind" json:"kind"`
	DebounceSeconds *int               `yaml:"debounce_seconds" json:"debounce_seconds"`
	Rules           []NotificationRule `yaml:"rules" json:"rules"`
}

// NotificationRule maps events to recipients.
type NotificationRule struct {
	Name            string                  `yaml:"name" json:"name"`
	Events          []string                `yaml:"events" json:"events"`
	Recipients      []NotificationRecipient `yaml:"recipients" json:"recipients"`
	DebounceSeconds *int                    `yaml:"debounce_seconds,omitempty" json:"debounce_seconds,omitempty"`
	Template        string                  `yaml:"template,omitempty" json:"template,omitempty"`
}

// NotificationRecipient targets one PDM user, project team, or dynamic PR
// role (pr_author or reviewers).
type NotificationRecipient struct {
	User string `yaml:"user,omitempty" json:"user,omitempty"`
	Team string `yaml:"team,omitempty" json:"team,omitempty"`
	Role string `yaml:"role,omitempty" json:"role,omitempty"`
}

// PermissionRequirement names the permission atom required for an operation.
type PermissionRequirement struct {
	Permission string `yaml:"permission" json:"permission"`
}

// LockPolicy is the policies/lock.yaml schema.
type LockPolicy struct {
	APIVersion               string                `yaml:"apiVersion" json:"apiVersion"`
	Kind                     string                `yaml:"kind" json:"kind"`
	LeaseHours               *int                  `yaml:"lease_hours" json:"lease_hours"`
	HeartbeatIntervalMinutes *int                  `yaml:"heartbeat_interval_minutes" json:"heartbeat_interval_minutes"`
	ExcludePaths             []string              `yaml:"exclude_paths,omitempty" json:"exclude_paths,omitempty"`
	ForceUnlock              PermissionRequirement `yaml:"force_unlock" json:"force_unlock"`
	Transfer                 PermissionRequirement `yaml:"transfer" json:"transfer"`
}

// JobTemplateEntry is one job in templates/ci.yaml.
type JobTemplateEntry struct {
	Name                  string            `yaml:"name" json:"name"`
	Workflow              string            `yaml:"workflow" json:"workflow"`
	Executor              string            `yaml:"executor,omitempty" json:"executor,omitempty"`
	WorkingDirectory      string            `yaml:"working_directory,omitempty" json:"working_directory,omitempty"`
	Command               []string          `yaml:"command,omitempty" json:"command,omitempty"`
	Script                string            `yaml:"script,omitempty" json:"script,omitempty"`
	Image                 string            `yaml:"image,omitempty" json:"image,omitempty"`
	Environment           map[string]string `yaml:"environment,omitempty" json:"environment,omitempty"`
	Artifacts             []string          `yaml:"artifacts,omitempty" json:"artifacts,omitempty"`
	RequiredEngineVersion string            `yaml:"required_engine_version,omitempty" json:"required_engine_version,omitempty"`
	RequiredAdapters      []string          `yaml:"required_adapters,omitempty" json:"required_adapters,omitempty"`
	RequiredCapabilities  []string          `yaml:"required_capabilities,omitempty" json:"required_capabilities,omitempty"`
	TimeoutSeconds        int               `yaml:"timeout_seconds,omitempty" json:"timeout_seconds,omitempty"`
}

// JobTemplate is the templates/ci.yaml schema.
type JobTemplate struct {
	APIVersion string             `yaml:"apiVersion" json:"apiVersion"`
	Kind       string             `yaml:"kind" json:"kind"`
	Jobs       []JobTemplateEntry `yaml:"jobs" json:"jobs"`
}

// RBACPolicy is the compiled RBAC section.
type RBACPolicy struct {
	Teams       []Team          `json:"teams"`
	Permissions []string        `json:"permissions"`
	Roles       map[string]Role `json:"roles"`
}

// RepoMetadata is the compiled repo metadata schema.
type RepoMetadata struct {
	Fields []FieldSchema `json:"fields"`
}

// WorkItemMetadata is the compiled Issue/PR metadata schema.
type WorkItemMetadata struct {
	Fields     []FieldSchema `json:"fields"`
	IssueTypes []IssueType   `json:"issue_types"`
	Labels     []string      `json:"labels"`
}

// MetadataPolicy is the compiled metadata section.
type MetadataPolicy struct {
	Repo      RepoMetadata     `json:"repo"`
	WorkItems WorkItemMetadata `json:"work_items"`
}

// WorkflowPolicy is the compiled workflow section.
type WorkflowPolicy struct {
	Approval               *ApprovalPolicy        `json:"approval,omitempty"`
	RepoLifecycle          []RepoWorkflowRule     `json:"repo_lifecycle"`
	RepoLifecycleNarrowing RepoLifecycleNarrowing `json:"repo_lifecycle_narrowing"`
	IssuesPR               []IssuePRWorkflowRule  `json:"issues_pr"`
}

// RepoLifecycleNarrowing is derived from repository lifecycle workflow rules:
// statuses that make the repository read-only and teams hidden per status.
type RepoLifecycleNarrowing struct {
	ReadOnlyStates     []string            `json:"read_only_states"`
	HiddenTeamsByState map[string][]string `json:"hidden_teams_by_state"`
}

// NotificationPolicy is the compiled notification policy.
type NotificationPolicy struct {
	DebounceSeconds int                `json:"debounce_seconds"`
	Rules           []NotificationRule `json:"rules"`
}

// LockPolicyCompiled is the compiled lock policy.
type LockPolicyCompiled struct {
	LeaseHours               *int                  `json:"lease_hours"`
	HeartbeatIntervalMinutes int                   `json:"heartbeat_interval_minutes"`
	ExcludePaths             []string              `json:"exclude_paths,omitempty"`
	ForceUnlock              PermissionRequirement `json:"force_unlock"`
	Transfer                 PermissionRequirement `json:"transfer"`
}

// JobTemplateContent is the compiled CI job template.
type JobTemplateContent struct {
	Jobs []JobTemplateEntry `json:"jobs"`
}

// TemplatesPolicy is the compiled templates section.
type TemplatesPolicy struct {
	CI    JobTemplateContent `json:"ci"`
	Issue map[string]string  `json:"issue"`
	PR    string             `json:"pr"`
}

// CompiledPolicy is the canonical deterministic policy snapshot stored in
// compiled_policies.policy_blob_json.
type CompiledPolicy struct {
	SchemaVersion string             `json:"schema_version"`
	RBAC          RBACPolicy         `json:"rbac"`
	Metadata      MetadataPolicy     `json:"metadata"`
	Workflows     WorkflowPolicy     `json:"workflows"`
	Notifications NotificationPolicy `json:"notifications"`
	LockPolicy    LockPolicyCompiled `json:"lock_policy"`
	Templates     TemplatesPolicy    `json:"templates"`
}

//go:embed templates
var templateFS embed.FS

// DefaultTemplateFiles returns the embedded default .parametron template tree
// keyed by repository-relative path.
func DefaultTemplateFiles() (map[string][]byte, error) {
	return DefaultTemplateFilesWithApprovals(1)
}

// DefaultTemplateFilesWithApprovals returns the embedded default .parametron
// template tree with workflows/repo-lifecycle.yaml approval.needed set to
// approvals. The approval value 1 returns the byte-identical default tree.
func DefaultTemplateFilesWithApprovals(approvals int) (map[string][]byte, error) {
	return DefaultTemplateFilesWithApprovalSettings(approvals, true)
}

// DefaultTemplateFilesWithApprovalSettings returns the embedded default
// .parametron template tree with approval.needed and approval.ask_again set.
// approvals 1 with askAgain true returns the byte-identical default tree.
func DefaultTemplateFilesWithApprovalSettings(approvals int, askAgain bool) (map[string][]byte, error) {
	if approvals < 0 || approvals > 3 {
		return nil, fmt.Errorf("approvals must be between 0 and 3")
	}
	files := make(map[string][]byte)
	err := fs.WalkDir(templateFS, "templates", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		data, err := templateFS.ReadFile(path)
		if err != nil {
			return err
		}
		relative := strings.TrimPrefix(path, "templates/")
		if (approvals != 1 || !askAgain) && relative == "workflows/repo-lifecycle.yaml" {
			const marker = "approval:\n  team: managers\n  needed: 1\n  ask_again: true\n"
			replacement := fmt.Sprintf("approval:\n  team: managers\n  needed: %d\n  ask_again: %t\n", approvals, askAgain)
			if !bytes.Contains(data, []byte(marker)) {
				return fmt.Errorf("default repo-lifecycle template missing approval block")
			}
			data = []byte(strings.Replace(string(data), marker, replacement, 1))
		}
		files[relative] = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}
