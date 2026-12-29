package policy

import (
	"fmt"
	pathpkg "path"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

var (
	slugPattern           = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	environmentKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	fieldKeyPattern       = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	permissionPattern     = regexp.MustCompile(`^[a-z][a-z0-9-]*:[a-z][a-z0-9_-]*$`)
	userNamePattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	markdownTemplateFile  = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*\.md$`)
)

var allowedFieldTypes = map[string]struct{}{
	"string": {}, "single-select": {}, "multi-select": {}, "labels": {},
	"user": {}, "team": {}, "date": {}, "number": {}, "boolean": {},
}

var allowedRepoEvents = map[string]struct{}{
	"repo.first_checkin": {}, "manual.transition": {}, "pr.approved": {}, "pr.merged": {},
}

var allowedIssuePREvents = map[string]struct{}{
	"issue.opened": {}, "issue.field_changed": {}, "issue.sub_issues_completed": {},
	"pr.opened": {}, "pr.review_submitted": {}, "pr.ci_completed": {}, "pr.merged": {},
}

var allowedGuards = map[string]struct{}{
	"locks_empty": {}, "ci_passed": {}, "metadata_required": {},
	"blocking-issues-closed": {}, "sub-issues-completed": {},
}

var allowedNotificationRoles = map[string]struct{}{
	"pr_author": {}, "reviewers": {},
}

var allowedNotificationEvents = map[string]struct{}{
	"issue.opened": {}, "issue.closed": {}, "issue.title_changed": {}, "issue.body_edited": {},
	"issue.checklist_toggled": {}, "issue.field_changed": {},
	"pr.opened": {}, "pr.review_requested": {}, "pr.changes_requested": {}, "pr.approved": {}, "pr.merged": {},
	"repo.created": {}, "repo.deleted": {}, "repo.checkin": {},
	"project.updated": {}, "project.archived": {}, "project.unarchived": {}, "project.deleted": {},
	"repo.updated": {}, "repo.archived": {}, "repo.unarchived": {},
	"repo.lock_acquired": {}, "repo.lock_expired": {}, "repo.lock_transferred": {}, "repo.lock_force_unlocked": {},
	"repo.metadata_changed": {}, "ci.failed": {}, "ci.passed": {},
}

func validateEnvelope(file, apiVersion, kind, expectedKind string, diags *[]Diagnostic) bool {
	valid := true
	if strings.TrimSpace(apiVersion) == "" {
		addDiag(diags, "missing_required", file, "apiVersion", "apiVersion is required")
		valid = false
	} else if apiVersion != APIVersion {
		addDiag(diags, "invalid_value", file, "apiVersion", fmt.Sprintf("apiVersion must be %q", APIVersion))
		valid = false
	}
	if strings.TrimSpace(kind) == "" {
		addDiag(diags, "missing_required", file, "kind", "kind is required")
		valid = false
	} else if kind != expectedKind {
		addDiag(diags, "invalid_value", file, "kind", fmt.Sprintf("kind must be %q", expectedKind))
		valid = false
	}
	return valid
}

func validateTeamCatalog(catalog *TeamCatalog, diags *[]Diagnostic) bool {
	if !validateEnvelope("rbac/teams.yaml", catalog.APIVersion, catalog.Kind, "TeamCatalog", diags) {
		return false
	}
	if len(catalog.Teams) == 0 {
		addDiag(diags, "missing_required", "rbac/teams.yaml", "teams", "at least one team is required")
	}
	seen := map[string]struct{}{}
	for i, team := range catalog.Teams {
		path := fmt.Sprintf("teams[%d]", i)
		if !slugPattern.MatchString(team.Slug) {
			addDiag(diags, "invalid_pattern", "rbac/teams.yaml", path+".slug",
				"team slug must match ^[a-z0-9]+(?:-[a-z0-9]+)*$")
		}
		if _, exists := seen[team.Slug]; exists && team.Slug != "" {
			addDiag(diags, "duplicate_value", "rbac/teams.yaml", path+".slug", fmt.Sprintf("duplicate team slug %q", team.Slug))
		}
		seen[team.Slug] = struct{}{}
		if strings.TrimSpace(team.Name) == "" {
			addDiag(diags, "missing_required", "rbac/teams.yaml", path+".name", "team name is required")
		}
		if strings.TrimSpace(team.Role) == "" {
			addDiag(diags, "missing_required", "rbac/teams.yaml", path+".role", "team role is required")
		} else if !fieldKeyPattern.MatchString(team.Role) {
			addDiag(diags, "invalid_pattern", "rbac/teams.yaml", path+".role", "role name must match ^[a-z][a-z0-9_-]{0,63}$")
		}
	}
	return true
}

func validateRolePolicy(policy *RolePolicy, diags *[]Diagnostic) bool {
	if !validateEnvelope("rbac/roles.yaml", policy.APIVersion, policy.Kind, "RolePolicy", diags) {
		return false
	}
	if len(policy.Permissions) == 0 {
		addDiag(diags, "missing_required", "rbac/roles.yaml", "permissions", "at least one permission atom is required")
	}
	atoms := map[string]struct{}{}
	for i, permission := range policy.Permissions {
		path := fmt.Sprintf("permissions[%d]", i)
		if !permissionPattern.MatchString(permission) {
			addDiag(diags, "invalid_pattern", "rbac/roles.yaml", path,
				"permission atom must match ^[a-z][a-z0-9-]*:[a-z][a-z0-9_-]*$")
		}
		if _, exists := atoms[permission]; exists && permission != "" {
			addDiag(diags, "duplicate_value", "rbac/roles.yaml", path, fmt.Sprintf("duplicate permission atom %q", permission))
		}
		atoms[permission] = struct{}{}
	}
	if len(atoms) > 0 {
		if _, ok := atoms["policy:admin"]; !ok {
			addDiag(diags, "invalid_value", "rbac/roles.yaml", "permissions",
				"permission atom \"policy:admin\" is required")
		}
	}
	if len(policy.Roles) == 0 {
		addDiag(diags, "missing_required", "rbac/roles.yaml", "roles", "at least one role is required")
	}
	hasPolicyAdmin := false
	for name, role := range policy.Roles {
		path := "roles." + name
		if !fieldKeyPattern.MatchString(name) {
			addDiag(diags, "invalid_pattern", "rbac/roles.yaml", path, "role name must match ^[a-z][a-z0-9_-]{0,63}$")
		}
		if len(role.Permissions) == 0 {
			addDiag(diags, "missing_required", "rbac/roles.yaml", path+".permissions", "at least one permission is required")
		}
		seen := map[string]struct{}{}
		for i, permission := range role.Permissions {
			permissionPath := fmt.Sprintf("%s.permissions[%d]", path, i)
			if len(atoms) > 0 {
				if _, ok := atoms[permission]; !ok {
					addDiag(diags, "unknown_reference", "rbac/roles.yaml", permissionPath,
						fmt.Sprintf("permission %q is not declared in permissions", permission))
				}
			}
			if _, exists := seen[permission]; exists && permission != "" {
				addDiag(diags, "duplicate_value", "rbac/roles.yaml", permissionPath,
					fmt.Sprintf("duplicate permission %q in role", permission))
			}
			seen[permission] = struct{}{}
			if permission == "policy:admin" {
				hasPolicyAdmin = true
			}
		}
	}
	if len(policy.Roles) > 0 && !hasPolicyAdmin {
		addDiag(diags, "invalid_value", "rbac/roles.yaml", "roles",
			"at least one role must include the policy:admin permission")
	}
	return true
}

func validateRepoMetadata(schema *RepoMetadataSchema, diags *[]Diagnostic) bool {
	if !validateEnvelope("metadata/repo.yaml", schema.APIVersion, schema.Kind, "RepoMetadataSchema", diags) {
		return false
	}
	if len(schema.Fields) == 0 {
		addDiag(diags, "missing_required", "metadata/repo.yaml", "fields", "at least one field is required")
	}
	validateFieldList(schema.Fields, "metadata/repo.yaml", nil, diags)
	return true
}

func validateWorkItemMetadata(schema *WorkItemMetadataSchema, diags *[]Diagnostic) bool {
	if !validateEnvelope("metadata/issues-pr.yaml", schema.APIVersion, schema.Kind, "WorkItemMetadataSchema", diags) {
		return false
	}
	if len(schema.Fields) == 0 {
		addDiag(diags, "missing_required", "metadata/issues-pr.yaml", "fields", "at least one field is required")
	}
	fields := validateFieldList(schema.Fields, "metadata/issues-pr.yaml", nil, diags)
	if len(schema.IssueTypes) == 0 {
		addDiag(diags, "missing_required", "metadata/issues-pr.yaml", "issue_types", "at least one issue type is required")
	}
	typeSeen := map[string]struct{}{}
	for i, issueType := range schema.IssueTypes {
		path := fmt.Sprintf("issue_types[%d]", i)
		if !slugPattern.MatchString(issueType.Slug) {
			addDiag(diags, "invalid_pattern", "metadata/issues-pr.yaml", path+".slug",
				"issue type slug must match ^[a-z0-9]+(?:-[a-z0-9]+)*$")
		}
		if _, exists := typeSeen[issueType.Slug]; exists && issueType.Slug != "" {
			addDiag(diags, "duplicate_value", "metadata/issues-pr.yaml", path+".slug",
				fmt.Sprintf("duplicate issue type slug %q", issueType.Slug))
		}
		typeSeen[issueType.Slug] = struct{}{}
		if strings.TrimSpace(issueType.Name) == "" {
			addDiag(diags, "missing_required", "metadata/issues-pr.yaml", path+".name", "issue type name is required")
		}
		if len(issueType.Fields) == 0 {
			addDiag(diags, "missing_required", "metadata/issues-pr.yaml", path+".fields", "at least one field reference is required")
		}
		fieldSeen := map[string]struct{}{}
		for j, fieldKey := range issueType.Fields {
			fieldPath := fmt.Sprintf("%s.fields[%d]", path, j)
			if _, exists := fieldSeen[fieldKey]; exists && fieldKey != "" {
				addDiag(diags, "duplicate_value", "metadata/issues-pr.yaml", fieldPath,
					fmt.Sprintf("duplicate field reference %q", fieldKey))
			}
			fieldSeen[fieldKey] = struct{}{}
			if len(fields) > 0 {
				if _, exists := fields[fieldKey]; !exists {
					addDiag(diags, "unknown_reference", "metadata/issues-pr.yaml", fieldPath,
						fmt.Sprintf("field %q is not declared in fields", fieldKey))
				}
			}
		}
	}
	labelSeen := map[string]struct{}{}
	for i, label := range schema.Labels {
		labelPath := fmt.Sprintf("labels[%d]", i)
		if strings.TrimSpace(label) == "" {
			addDiag(diags, "invalid_value", "metadata/issues-pr.yaml", labelPath, "label must not be empty")
		}
		if _, exists := labelSeen[label]; exists && label != "" {
			addDiag(diags, "duplicate_value", "metadata/issues-pr.yaml", labelPath, fmt.Sprintf("duplicate label %q", label))
		}
		labelSeen[label] = struct{}{}
	}
	return true
}

func validateFieldList(fields []FieldSchema, file string, teams map[string]struct{}, diags *[]Diagnostic) map[string]FieldSchema {
	result := make(map[string]FieldSchema, len(fields))
	seen := map[string]struct{}{}
	for i := range fields {
		field := fields[i]
		path := fmt.Sprintf("fields[%d]", i)
		if !fieldKeyPattern.MatchString(field.Key) {
			addDiag(diags, "invalid_pattern", file, path+".key", "field key must match ^[a-z][a-z0-9_-]{0,63}$")
		}
		if _, exists := seen[field.Key]; exists && field.Key != "" {
			addDiag(diags, "duplicate_value", file, path+".key", fmt.Sprintf("duplicate field key %q", field.Key))
		}
		seen[field.Key] = struct{}{}
		result[field.Key] = field
		validateSingleField(field, file, path, teams, diags)
	}
	return result
}

func validateSingleField(field FieldSchema, file, path string, teams map[string]struct{}, diags *[]Diagnostic) {
	if _, ok := allowedFieldTypes[field.Type]; !ok {
		addDiag(diags, "invalid_value", file, path+".type",
			"field type must be one of string, single-select, multi-select, labels, user, team, date, number, boolean")
		return
	}
	isSelect := field.Type == "single-select" || field.Type == "multi-select"
	if isSelect {
		if len(field.Options) == 0 {
			addDiag(diags, "missing_required", file, path+".options", "select fields require non-empty options")
		}
		optionSeen := map[string]struct{}{}
		for j, option := range field.Options {
			optionPath := fmt.Sprintf("%s.options[%d]", path, j)
			if strings.TrimSpace(option) == "" {
				addDiag(diags, "invalid_value", file, optionPath, "option must not be empty")
			}
			if _, exists := optionSeen[option]; exists && option != "" {
				addDiag(diags, "duplicate_value", file, optionPath, fmt.Sprintf("duplicate option %q", option))
			}
			optionSeen[option] = struct{}{}
		}
	} else if len(field.Options) > 0 {
		addDiag(diags, "invalid_value", file, path+".options", "options are only valid for single-select or multi-select fields")
	}
	if field.Default != nil {
		validateFieldValue(field, field.Default, file, path+".default", teams, diags)
	}
}

func validateFieldValue(field FieldSchema, value any, file, path string, teams map[string]struct{}, diags *[]Diagnostic) bool {
	switch field.Type {
	case "single-select":
		text, ok := value.(string)
		if !ok {
			addDiag(diags, "invalid_value", file, path, "value must be a string")
			return false
		}
		if !stringInSlice(text, field.Options) {
			addDiag(diags, "invalid_value", file, path, fmt.Sprintf("value %q is not an allowed option", text))
			return false
		}
	case "multi-select":
		values, ok := stringSliceValue(value)
		if !ok {
			addDiag(diags, "invalid_value", file, path, "value must be a list of strings")
			return false
		}
		seen := map[string]struct{}{}
		for _, item := range values {
			if !stringInSlice(item, field.Options) {
				addDiag(diags, "invalid_value", file, path, fmt.Sprintf("value %q is not an allowed option", item))
				return false
			}
			if _, exists := seen[item]; exists {
				addDiag(diags, "duplicate_value", file, path, fmt.Sprintf("duplicate value %q", item))
				return false
			}
			seen[item] = struct{}{}
		}
	case "labels":
		values, ok := stringSliceValue(value)
		if !ok {
			addDiag(diags, "invalid_value", file, path, "value must be a list of strings")
			return false
		}
		seen := map[string]struct{}{}
		for _, item := range values {
			if strings.TrimSpace(item) == "" {
				addDiag(diags, "invalid_value", file, path, "label must not be empty")
				return false
			}
			if _, exists := seen[item]; exists {
				addDiag(diags, "duplicate_value", file, path, fmt.Sprintf("duplicate label %q", item))
				return false
			}
			seen[item] = struct{}{}
		}
	case "user":
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			addDiag(diags, "invalid_value", file, path, "value must be a non-empty user name")
			return false
		}
	case "team":
		text, ok := value.(string)
		if !ok || strings.TrimSpace(text) == "" {
			addDiag(diags, "invalid_value", file, path, "value must be a non-empty team slug")
			return false
		}
		if len(teams) > 0 {
			if _, exists := teams[text]; !exists {
				addDiag(diags, "unknown_reference", file, path, fmt.Sprintf("team %q is not defined in rbac/teams.yaml", text))
				return false
			}
		}
	case "date":
		text, ok := value.(string)
		if !ok {
			addDiag(diags, "invalid_value", file, path, "value must be a YYYY-MM-DD date string")
			return false
		}
		if _, err := time.Parse("2006-01-02", text); err != nil {
			addDiag(diags, "invalid_value", file, path, "value must be a YYYY-MM-DD date string")
			return false
		}
	case "number":
		switch value.(type) {
		case int, int64, uint64, float64:
		default:
			addDiag(diags, "invalid_value", file, path, "value must be a number")
			return false
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			addDiag(diags, "invalid_value", file, path, "value must be a boolean")
			return false
		}
	case "string":
		if _, ok := value.(string); !ok {
			addDiag(diags, "invalid_value", file, path, "value must be a string")
			return false
		}
	}
	return true
}

func validateRepoWorkflow(workflow *RepoWorkflow, repoFields map[string]FieldSchema, teams map[string]struct{}, diags *[]Diagnostic) bool {
	file := "workflows/repo-lifecycle.yaml"
	if !validateEnvelope(file, workflow.APIVersion, workflow.Kind, "RepoWorkflow", diags) {
		return false
	}
	if len(workflow.Rules) == 0 {
		addDiag(diags, "missing_required", file, "rules", "at least one rule is required")
	}
	validateRepoWorkflowApproval(workflow.Approval, teams, diags)
	names := map[string]struct{}{}
	for i, rule := range workflow.Rules {
		path := fmt.Sprintf("rules[%d]", i)
		validateRuleBasics(file, path, rule.Name, rule.Event, allowedRepoEvents, names, diags)
		if rule.When != nil {
			conditionPath := path + ".when"
			if strings.TrimSpace(rule.When.Field) == "" {
				addDiag(diags, "missing_required", file, conditionPath+".field", "condition field is required")
			} else if len(repoFields) > 0 {
				if _, exists := repoFields[rule.When.Field]; !exists {
					addDiag(diags, "unknown_reference", file, conditionPath+".field",
						fmt.Sprintf("field %q is not declared in metadata/repo.yaml", rule.When.Field))
				}
			}
			if rule.When.Equals == nil {
				addDiag(diags, "missing_required", file, conditionPath+".equals", "condition equals value is required")
			} else if field, exists := repoFields[rule.When.Field]; exists {
				validateFieldValue(field, rule.When.Equals, file, conditionPath+".equals", teams, diags)
			}
		}
		validateGuards(file, path, rule.Guards, diags)
		hasReadOnly := false
		hasHide := false
		hasStatusAction := false
		for j, action := range rule.Actions {
			validateWorkflowAction(file, fmt.Sprintf("%s.actions[%d]", path, j), action, "repo", repoFields, nil, teams, diags)
			switch action.Type {
			case "set-repo-readonly":
				hasReadOnly = true
			case "hide-repo-from-teams":
				hasHide = true
			case "set-repo-metadata":
				if action.Field == "status" {
					if value, ok := action.Value.(string); ok && strings.TrimSpace(value) != "" {
						hasStatusAction = true
					}
				}
			}
		}
		if (hasReadOnly || hasHide) && !hasStatusAction {
			addDiag(diags, "invalid_value", file, path+".actions",
				"set-repo-readonly and hide-repo-from-teams require a set-repo-metadata status action in the same rule")
		}
	}
	return true
}

func validateRepoWorkflowApprovalYAML(data []byte, diags *[]Diagnostic) {
	file := "workflows/repo-lifecycle.yaml"
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return
	}
	document := &root
	if document.Kind == yaml.DocumentNode && len(document.Content) > 0 {
		document = document.Content[0]
	}
	if document.Kind != yaml.MappingNode {
		return
	}
	var approval *yaml.Node
	for i := 0; i+1 < len(document.Content); i += 2 {
		if document.Content[i].Value == "approval" {
			approval = document.Content[i+1]
			break
		}
	}
	if approval == nil {
		return
	}
	if approval.Kind == yaml.ScalarNode && approval.Tag == "!!null" {
		addDiag(diags, "invalid_value", file, "approval", "approval must be a mapping with team, needed, and ask_again")
		return
	}
	if approval.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(approval.Content); i += 2 {
		if approval.Content[i].Value != "needed" {
			continue
		}
		value := approval.Content[i+1]
		if value.Kind == yaml.ScalarNode && (value.Tag == "!!float" || value.Tag == "!!null") {
			addDiag(diags, "invalid_value", file, "approval.needed", "approval needed must be an integer between 0 and 3")
		}
		return
	}
}

func validateRepoWorkflowApproval(approval *ApprovalPolicy, teams map[string]struct{}, diags *[]Diagnostic) {
	if approval == nil {
		return
	}
	file := "workflows/repo-lifecycle.yaml"
	path := "approval"
	team := approval.Team
	if strings.TrimSpace(team) == "" {
		addDiag(diags, "missing_required", file, path+".team", "approval team is required")
	} else if len(teams) > 0 {
		if _, exists := teams[team]; !exists {
			addDiag(diags, "unknown_reference", file, path+".team",
				fmt.Sprintf("team %q is not defined in rbac/teams.yaml", team))
		}
	}
	if approval.Needed == nil {
		addDiag(diags, "missing_required", file, path+".needed", "approval needed is required")
	} else if *approval.Needed < 0 || *approval.Needed > 3 {
		addDiag(diags, "invalid_value", file, path+".needed", "approval needed must be between 0 and 3")
	}
	if approval.AskAgain == nil {
		addDiag(diags, "missing_required", file, path+".ask_again", "approval ask_again is required")
	}
}

func validateIssuePRWorkflow(
	workflow *IssuePRWorkflow,
	workItemFields map[string]FieldSchema,
	issueTypes map[string]struct{},
	teams map[string]struct{},
	diags *[]Diagnostic,
) bool {
	file := "workflows/issues-pr.yaml"
	if !validateEnvelope(file, workflow.APIVersion, workflow.Kind, "IssuePRWorkflow", diags) {
		return false
	}
	if len(workflow.Rules) == 0 {
		addDiag(diags, "missing_required", file, "rules", "at least one rule is required")
	}
	names := map[string]struct{}{}
	for i, rule := range workflow.Rules {
		path := fmt.Sprintf("rules[%d]", i)
		validateRuleBasics(file, path, rule.Name, rule.Event, allowedIssuePREvents, names, diags)
		if rule.When != nil {
			conditionPath := path + ".when"
			if rule.When.IssueType == "" && rule.When.Field == "" {
				addDiag(diags, "missing_required", file, conditionPath, "condition requires issue_type or field")
			}
			if rule.When.IssueType != "" && len(issueTypes) > 0 {
				if _, exists := issueTypes[rule.When.IssueType]; !exists {
					addDiag(diags, "unknown_reference", file, conditionPath+".issue_type",
						fmt.Sprintf("issue type %q is not declared in metadata/issues-pr.yaml", rule.When.IssueType))
				}
			}
			if rule.When.Field != "" {
				field, exists := workItemFields[rule.When.Field]
				if len(workItemFields) > 0 && !exists {
					addDiag(diags, "unknown_reference", file, conditionPath+".field",
						fmt.Sprintf("field %q is not declared in metadata/issues-pr.yaml", rule.When.Field))
				}
				if rule.When.Equals == nil {
					addDiag(diags, "missing_required", file, conditionPath+".equals", "condition equals value is required")
				} else if exists {
					validateFieldValue(field, rule.When.Equals, file, conditionPath+".equals", teams, diags)
				}
			} else if rule.When.Equals != nil {
				addDiag(diags, "unexpected_field", file, conditionPath+".equals",
					"equals is only valid when field is set")
			}
		}
		validateGuards(file, path, rule.Guards, diags)
		for j, action := range rule.Actions {
			validateWorkflowAction(file, fmt.Sprintf("%s.actions[%d]", path, j), action, "issues-pr", nil, workItemFields, teams, diags)
		}
	}
	return true
}

func validateRuleBasics(file, path, name, event string, allowedEvents map[string]struct{}, names map[string]struct{}, diags *[]Diagnostic) {
	if !slugPattern.MatchString(name) {
		addDiag(diags, "invalid_pattern", file, path+".name", "rule name must match ^[a-z0-9]+(?:-[a-z0-9]+)*$")
	}
	if _, exists := names[name]; exists && name != "" {
		addDiag(diags, "duplicate_value", file, path+".name", fmt.Sprintf("duplicate rule name %q", name))
	}
	names[name] = struct{}{}
	if strings.TrimSpace(event) == "" {
		addDiag(diags, "missing_required", file, path+".event", "event is required")
	} else if _, ok := allowedEvents[event]; !ok {
		addDiag(diags, "invalid_value", file, path+".event", fmt.Sprintf("unsupported event %q", event))
	}
}

func validateGuards(file, path string, guards []string, diags *[]Diagnostic) {
	seen := map[string]struct{}{}
	for i, guard := range guards {
		guardPath := fmt.Sprintf("%s.guards[%d]", path, i)
		if _, ok := allowedGuards[guard]; !ok {
			addDiag(diags, "invalid_value", file, guardPath, fmt.Sprintf("unsupported guard %q", guard))
		}
		if _, exists := seen[guard]; exists {
			addDiag(diags, "duplicate_value", file, guardPath, fmt.Sprintf("duplicate guard %q", guard))
		}
		seen[guard] = struct{}{}
	}
}

func validateWorkflowAction(
	file, path string,
	action WorkflowAction,
	scope string,
	repoFields map[string]FieldSchema,
	workItemFields map[string]FieldSchema,
	teams map[string]struct{},
	diags *[]Diagnostic,
) {
	switch action.Type {
	case "set-repo-metadata":
		if scope != "repo" {
			addDiag(diags, "invalid_value", file, path+".type", "set-repo-metadata is only valid in repo-lifecycle workflows")
			return
		}
		if strings.TrimSpace(action.Field) == "" {
			addDiag(diags, "missing_required", file, path+".field", "field is required")
		} else if len(repoFields) > 0 {
			if _, exists := repoFields[action.Field]; !exists {
				addDiag(diags, "unknown_reference", file, path+".field",
					fmt.Sprintf("field %q is not declared in metadata/repo.yaml", action.Field))
			}
		}
		if action.Value == nil {
			addDiag(diags, "missing_required", file, path+".value", "value is required")
		} else if field, exists := repoFields[action.Field]; exists {
			validateFieldValue(field, action.Value, file, path+".value", teams, diags)
		}
		if action.Team != "" {
			addDiag(diags, "unexpected_field", file, path+".team", "team is not valid for set-repo-metadata")
		}
		if len(action.Teams) > 0 {
			addDiag(diags, "unexpected_field", file, path+".teams", "teams is not valid for set-repo-metadata")
		}
	case "hide-repo-from-teams":
		if scope != "repo" {
			addDiag(diags, "invalid_value", file, path+".type", "hide-repo-from-teams is only valid in repo-lifecycle workflows")
			return
		}
		if len(action.Teams) == 0 {
			addDiag(diags, "missing_required", file, path+".teams", "teams is required")
		}
		seen := map[string]struct{}{}
		for i, team := range action.Teams {
			teamPath := fmt.Sprintf("%s.teams[%d]", path, i)
			if _, exists := seen[team]; exists {
				addDiag(diags, "duplicate_value", file, teamPath, fmt.Sprintf("duplicate team %q", team))
			}
			seen[team] = struct{}{}
			if len(teams) > 0 {
				if _, exists := teams[team]; !exists {
					addDiag(diags, "unknown_reference", file, teamPath,
						fmt.Sprintf("team %q is not defined in rbac/teams.yaml", team))
				}
			}
		}
		if action.Field != "" {
			addDiag(diags, "unexpected_field", file, path+".field", "field is not valid for hide-repo-from-teams")
		}
		if action.Value != nil {
			addDiag(diags, "unexpected_field", file, path+".value", "value is not valid for hide-repo-from-teams")
		}
		if action.Team != "" {
			addDiag(diags, "unexpected_field", file, path+".team", "team is not valid for hide-repo-from-teams")
		}
	case "set-repo-readonly":
		if scope != "repo" {
			addDiag(diags, "invalid_value", file, path+".type", "set-repo-readonly is only valid in repo-lifecycle workflows")
			return
		}
		if action.Field != "" {
			addDiag(diags, "unexpected_field", file, path+".field", "field is not valid for set-repo-readonly")
		}
		if action.Value != nil {
			addDiag(diags, "unexpected_field", file, path+".value", "value is not valid for set-repo-readonly")
		}
		if action.Team != "" {
			addDiag(diags, "unexpected_field", file, path+".team", "team is not valid for set-repo-readonly")
		}
		if len(action.Teams) > 0 {
			addDiag(diags, "unexpected_field", file, path+".teams", "teams is not valid for set-repo-readonly")
		}
	case "set-work-item-field":
		if scope != "issues-pr" {
			addDiag(diags, "invalid_value", file, path+".type", "set-work-item-field is only valid in issues-pr workflows")
			return
		}
		if strings.TrimSpace(action.Field) == "" {
			addDiag(diags, "missing_required", file, path+".field", "field is required")
		} else if len(workItemFields) > 0 {
			if _, exists := workItemFields[action.Field]; !exists {
				addDiag(diags, "unknown_reference", file, path+".field",
					fmt.Sprintf("field %q is not declared in metadata/issues-pr.yaml", action.Field))
			}
		}
		if action.Value == nil {
			addDiag(diags, "missing_required", file, path+".value", "value is required")
		} else if field, exists := workItemFields[action.Field]; exists {
			validateFieldValue(field, action.Value, file, path+".value", teams, diags)
		}
		if action.Team != "" {
			addDiag(diags, "unexpected_field", file, path+".team", "team is not valid for set-work-item-field")
		}
		if len(action.Teams) > 0 {
			addDiag(diags, "unexpected_field", file, path+".teams", "teams is not valid for set-work-item-field")
		}
	case "assign-reviewer":
		if scope != "issues-pr" {
			addDiag(diags, "invalid_value", file, path+".type", "assign-reviewer is only valid in issues-pr workflows")
			return
		}
		if strings.TrimSpace(action.Team) == "" {
			addDiag(diags, "missing_required", file, path+".team", "team is required")
		} else if len(teams) > 0 {
			if _, exists := teams[action.Team]; !exists {
				addDiag(diags, "unknown_reference", file, path+".team",
					fmt.Sprintf("team %q is not defined in rbac/teams.yaml", action.Team))
			}
		}
		if action.Field != "" {
			addDiag(diags, "unexpected_field", file, path+".field", "field is not valid for assign-reviewer")
		}
		if action.Value != nil {
			addDiag(diags, "unexpected_field", file, path+".value", "value is not valid for assign-reviewer")
		}
		if len(action.Teams) > 0 {
			addDiag(diags, "unexpected_field", file, path+".teams", "teams is not valid for assign-reviewer")
		}
	default:
		addDiag(diags, "invalid_value", file, path+".type", fmt.Sprintf("unsupported action type %q", action.Type))
	}
}

func validateNotificationRules(rules *NotificationRules, teams map[string]struct{}, diags *[]Diagnostic) bool {
	file := "notifications/rules.yaml"
	if !validateEnvelope(file, rules.APIVersion, rules.Kind, "NotificationRules", diags) {
		return false
	}
	if rules.DebounceSeconds == nil {
		addDiag(diags, "missing_required", file, "debounce_seconds", "debounce_seconds is required")
	} else if *rules.DebounceSeconds < 0 || *rules.DebounceSeconds > 3600 {
		addDiag(diags, "invalid_value", file, "debounce_seconds", "debounce_seconds must be between 0 and 3600")
	}
	if len(rules.Rules) == 0 {
		addDiag(diags, "missing_required", file, "rules", "at least one notification rule is required")
	}
	names := map[string]struct{}{}
	for i, rule := range rules.Rules {
		path := fmt.Sprintf("rules[%d]", i)
		if !slugPattern.MatchString(rule.Name) {
			addDiag(diags, "invalid_pattern", file, path+".name", "rule name must match ^[a-z0-9]+(?:-[a-z0-9]+)*$")
		}
		if _, exists := names[rule.Name]; exists && rule.Name != "" {
			addDiag(diags, "duplicate_value", file, path+".name", fmt.Sprintf("duplicate rule name %q", rule.Name))
		}
		names[rule.Name] = struct{}{}
		if len(rule.Events) == 0 {
			addDiag(diags, "missing_required", file, path+".events", "at least one event is required")
		}
		eventSeen := map[string]struct{}{}
		for j, event := range rule.Events {
			eventPath := fmt.Sprintf("%s.events[%d]", path, j)
			if _, ok := allowedNotificationEvents[event]; !ok {
				addDiag(diags, "invalid_value", file, eventPath, fmt.Sprintf("unsupported event %q", event))
			}
			if _, exists := eventSeen[event]; exists {
				addDiag(diags, "duplicate_value", file, eventPath, fmt.Sprintf("duplicate event %q", event))
			}
			eventSeen[event] = struct{}{}
		}
		if len(rule.Recipients) == 0 {
			addDiag(diags, "missing_required", file, path+".recipients", "at least one recipient is required")
		}
		for j, recipient := range rule.Recipients {
			recipientPath := fmt.Sprintf("%s.recipients[%d]", path, j)
			hasUser := strings.TrimSpace(recipient.User) != ""
			hasTeam := strings.TrimSpace(recipient.Team) != ""
			hasRole := strings.TrimSpace(recipient.Role) != ""
			setCount := 0
			if hasUser {
				setCount++
			}
			if hasTeam {
				setCount++
			}
			if hasRole {
				setCount++
			}
			if setCount != 1 {
				addDiag(diags, "invalid_value", file, recipientPath, "recipient must set exactly one of user, team, or role")
				continue
			}
			if hasUser && !userNamePattern.MatchString(recipient.User) {
				addDiag(diags, "invalid_pattern", file, recipientPath+".user",
					"user name must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$")
			}
			if hasTeam && len(teams) > 0 {
				if _, exists := teams[recipient.Team]; !exists {
					addDiag(diags, "unknown_reference", file, recipientPath+".team",
						fmt.Sprintf("team %q is not defined in rbac/teams.yaml", recipient.Team))
				}
			}
			if hasRole {
				if _, ok := allowedNotificationRoles[recipient.Role]; !ok {
					addDiag(diags, "invalid_value", file, recipientPath+".role",
						fmt.Sprintf("unsupported notification recipient role %q", recipient.Role))
				}
			}
		}
		if rule.DebounceSeconds != nil && (*rule.DebounceSeconds < 0 || *rule.DebounceSeconds > 3600) {
			addDiag(diags, "invalid_value", file, path+".debounce_seconds", "debounce_seconds must be between 0 and 3600")
		}
	}
	return true
}

func validateLockPolicy(lockPolicy *LockPolicy, permissions map[string]struct{}, diags *[]Diagnostic) bool {
	file := "policies/lock.yaml"
	if !validateEnvelope(file, lockPolicy.APIVersion, lockPolicy.Kind, "LockPolicy", diags) {
		return false
	}
	if lockPolicy.LeaseHours != nil && *lockPolicy.LeaseHours <= 0 {
		addDiag(diags, "invalid_value", file, "lease_hours", "lease_hours must be null or a positive integer")
	}
	if lockPolicy.HeartbeatIntervalMinutes == nil {
		addDiag(diags, "missing_required", file, "heartbeat_interval_minutes", "heartbeat_interval_minutes is required")
	} else if *lockPolicy.HeartbeatIntervalMinutes <= 0 {
		addDiag(diags, "invalid_value", file, "heartbeat_interval_minutes", "heartbeat_interval_minutes must be positive")
	} else if lockPolicy.LeaseHours != nil && *lockPolicy.LeaseHours > 0 {
		heartbeatMinutes := *lockPolicy.HeartbeatIntervalMinutes
		if heartbeatMinutes >= *lockPolicy.LeaseHours*60 {
			addDiag(diags, "invalid_value", file, "heartbeat_interval_minutes",
				"heartbeat interval must be shorter than the lock lease")
		}
	}
	seen := map[string]struct{}{}
	for i, pattern := range lockPolicy.ExcludePaths {
		path := fmt.Sprintf("exclude_paths[%d]", i)
		if err := validateExcludePattern(pattern); err != nil {
			addDiag(diags, "invalid_pattern", file, path, err.Error())
		}
		if _, exists := seen[pattern]; exists {
			addDiag(diags, "duplicate_value", file, path, fmt.Sprintf("duplicate exclude pattern %q", pattern))
		}
		seen[pattern] = struct{}{}
	}
	validatePermissionRequirement(file, "force_unlock", lockPolicy.ForceUnlock, permissions, diags)
	validatePermissionRequirement(file, "transfer", lockPolicy.Transfer, permissions, diags)
	return true
}

func validatePermissionRequirement(file, path string, requirement PermissionRequirement, permissions map[string]struct{}, diags *[]Diagnostic) {
	if strings.TrimSpace(requirement.Permission) == "" {
		addDiag(diags, "missing_required", file, path+".permission", "permission is required")
		return
	}
	if !permissionPattern.MatchString(requirement.Permission) {
		addDiag(diags, "invalid_pattern", file, path+".permission",
			"permission atom must match ^[a-z][a-z0-9-]*:[a-z][a-z0-9_-]*$")
		return
	}
	if len(permissions) > 0 {
		if _, ok := permissions[requirement.Permission]; !ok {
			addDiag(diags, "unknown_reference", file, path+".permission",
				fmt.Sprintf("permission %q is not declared in rbac/roles.yaml", requirement.Permission))
		}
	}
}

func validateExcludePattern(pattern string) error {
	if pattern == "" {
		return fmt.Errorf("exclude pattern must not be empty")
	}
	if strings.HasPrefix(pattern, "/") || strings.HasSuffix(pattern, "/") {
		return fmt.Errorf("exclude pattern must not start or end with a slash")
	}
	for _, r := range pattern {
		if r < 0x20 || r == 0x7f || r == '\\' {
			return fmt.Errorf("exclude pattern must not contain control characters or backslashes")
		}
	}
	for _, segment := range strings.Split(pattern, "/") {
		switch segment {
		case "", ".", "..":
			return fmt.Errorf("exclude pattern must not contain empty, '.', or '..' segments")
		}
		if strings.Contains(segment, "**") && segment != "**" {
			return fmt.Errorf("globstar '**' must be a complete path segment")
		}
	}
	return nil
}

func validJobExecutor(executor string) bool {
	return executor == "engine" || executor == "shell" || executor == "container"
}

func validateJobWorkingDirectory(file, path, value string, diags *[]Diagnostic) {
	if value == "" || value == "." {
		return
	}
	if strings.HasPrefix(value, "/") || strings.Contains(value, "\\") || strings.ContainsRune(value, 0) {
		addDiag(diags, "invalid_value", file, path+".working_directory", "working_directory must be a relative confined directory")
		return
	}
	cleaned := pathpkg.Clean(value)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		addDiag(diags, "invalid_value", file, path+".working_directory", "working_directory must not escape the workspace")
	}
}

func validateJobCommandOrScript(file, path string, command []string, script string, diags *[]Diagnostic) {
	if len(command) == 0 && strings.TrimSpace(script) == "" {
		addDiag(diags, "invalid_value", file, path+".command", "job requires a non-empty command or script")
		return
	}
	if len(command) > 0 && strings.TrimSpace(script) != "" {
		addDiag(diags, "invalid_value", file, path+".script", "command and script are mutually exclusive")
	}
	if len(command) > 0 {
		if strings.TrimSpace(command[0]) == "" {
			addDiag(diags, "invalid_value", file, path+".command[0]", "command executable must not be empty")
		}
		for i, arg := range command {
			if strings.ContainsRune(arg, 0) {
				addDiag(diags, "invalid_value", file, fmt.Sprintf("%s.command[%d]", path, i), "command argument must not contain NUL")
			}
		}
	}
	if strings.ContainsRune(script, 0) {
		addDiag(diags, "invalid_value", file, path+".script", "script must not contain NUL")
	}
	if len(script) > 65536 {
		addDiag(diags, "invalid_value", file, path+".script", "script must be at most 65536 characters")
	}
}

func validateJobEnvironment(file, path string, environment map[string]string, diags *[]Diagnostic) {
	keys := make([]string, 0, len(environment))
	for key := range environment {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		entryPath := path + ".environment." + key
		if !environmentKeyPattern.MatchString(key) {
			addDiag(diags, "invalid_pattern", file, entryPath, "environment key must be a valid shell variable name")
			continue
		}
		upper := strings.ToUpper(key)
		if upper == "PATH" || upper == "HOME" || upper == "TMPDIR" || upper == "LANG" ||
			strings.HasPrefix(upper, "PDM_") || strings.HasPrefix(upper, "PARAMETRON_") {
			addDiag(diags, "invalid_value", file, entryPath, "environment key is reserved by the runner boundary")
		}
		value := environment[key]
		if strings.ContainsRune(value, 0) || len(value) > 4096 {
			addDiag(diags, "invalid_value", file, entryPath, "environment value must be NUL-free and at most 4096 characters")
		}
	}
}

func validateJobArtifactPatterns(file, path string, artifacts []string, diags *[]Diagnostic) {
	seen := map[string]struct{}{}
	for i, pattern := range artifacts {
		entryPath := fmt.Sprintf("%s.artifacts[%d]", path, i)
		if strings.TrimSpace(pattern) == "" || strings.HasPrefix(pattern, "/") ||
			strings.Contains(pattern, "\\") || strings.ContainsRune(pattern, 0) {
			addDiag(diags, "invalid_value", file, entryPath, "artifact pattern must be a relative workspace path or glob")
			continue
		}
		cleaned := pathpkg.Clean(pattern)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			addDiag(diags, "invalid_value", file, entryPath, "artifact pattern must not escape the workspace")
			continue
		}
		if _, exists := seen[cleaned]; exists {
			addDiag(diags, "duplicate_value", file, entryPath, fmt.Sprintf("duplicate artifact pattern %q", pattern))
			continue
		}
		seen[cleaned] = struct{}{}
	}
}

func validateJobCapabilities(file, path string, capabilities []string, diags *[]Diagnostic) {
	seen := map[string]struct{}{}
	for i, capability := range capabilities {
		entryPath := fmt.Sprintf("%s.required_capabilities[%d]", path, i)
		if !slugPattern.MatchString(capability) {
			addDiag(diags, "invalid_pattern", file, entryPath, "capability must match ^[a-z0-9]+(?:-[a-z0-9]+)*$")
			continue
		}
		if _, exists := seen[capability]; exists {
			addDiag(diags, "duplicate_value", file, entryPath, fmt.Sprintf("duplicate capability %q", capability))
		}
		seen[capability] = struct{}{}
	}
}

func validateJobTemplate(template *JobTemplate, diags *[]Diagnostic) bool {
	file := "templates/ci.yaml"
	if !validateEnvelope(file, template.APIVersion, template.Kind, "JobTemplate", diags) {
		return false
	}
	if len(template.Jobs) == 0 {
		addDiag(diags, "missing_required", file, "jobs", "at least one job template is required")
	}
	names := map[string]struct{}{}
	for i, job := range template.Jobs {
		path := fmt.Sprintf("jobs[%d]", i)
		if !slugPattern.MatchString(job.Name) {
			addDiag(diags, "invalid_pattern", file, path+".name", "job name must match ^[a-z0-9]+(?:-[a-z0-9]+)*$")
		}
		if _, exists := names[job.Name]; exists && job.Name != "" {
			addDiag(diags, "duplicate_value", file, path+".name", fmt.Sprintf("duplicate job name %q", job.Name))
		}
		names[job.Name] = struct{}{}
		if job.Workflow != "" && !validJobExecutor(job.Workflow) {
			addDiag(diags, "invalid_value", file, path+".workflow", "workflow must be one of engine, shell, container")
		}
		if job.Executor != "" && !validJobExecutor(job.Executor) {
			addDiag(diags, "invalid_value", file, path+".executor", "executor must be one of engine, shell, container")
		}
		if job.Workflow != "" && job.Executor != "" && job.Workflow != job.Executor {
			addDiag(diags, "invalid_value", file, path+".executor", "executor must match workflow when both are declared")
		}
		executor := job.Executor
		if executor == "" {
			executor = job.Workflow
		}
		if executor == "" && job.Workflow == "" {
			addDiag(diags, "missing_required", file, path+".workflow", "workflow or executor is required")
		}
		if validJobExecutor(executor) {
			switch executor {
			case "engine":
				if job.WorkingDirectory != "" && job.WorkingDirectory != "." {
					addDiag(diags, "invalid_value", file, path+".working_directory", "working_directory is only supported for shell and container executors")
				}
				if len(job.Command) > 0 {
					addDiag(diags, "invalid_value", file, path+".command", "command is only supported for shell and container executors")
				}
				if strings.TrimSpace(job.Script) != "" {
					addDiag(diags, "invalid_value", file, path+".script", "script is only supported for shell and container executors")
				}
				if strings.TrimSpace(job.Image) != "" {
					addDiag(diags, "invalid_value", file, path+".image", "image is only supported for the container executor")
				}
				if len(job.Environment) > 0 {
					addDiag(diags, "invalid_value", file, path+".environment", "environment is only supported for shell and container executors")
				}
				if len(job.Artifacts) > 0 {
					addDiag(diags, "invalid_value", file, path+".artifacts", "artifacts are only supported for shell and container executors")
				}
			case "shell", "container":
				if executor == "shell" && strings.TrimSpace(job.Image) != "" {
					addDiag(diags, "invalid_value", file, path+".image", "image is only supported for the container executor")
				}
				if executor == "container" {
					image := strings.TrimSpace(job.Image)
					if image == "" {
						addDiag(diags, "missing_required", file, path+".image", "container job requires a non-empty image")
					} else if len(image) > 512 || strings.ContainsAny(image, " 	\r\n\x00") {
						addDiag(diags, "invalid_value", file, path+".image", "container image must be a single non-empty reference")
					}
				}
				validateJobWorkingDirectory(file, path, job.WorkingDirectory, diags)
				validateJobCommandOrScript(file, path, job.Command, job.Script, diags)
				validateJobEnvironment(file, path, job.Environment, diags)
				validateJobArtifactPatterns(file, path, job.Artifacts, diags)
			}
		}
		validateJobCapabilities(file, path, job.RequiredCapabilities, diags)
		if job.TimeoutSeconds < 0 || job.TimeoutSeconds > 3600 {
			addDiag(diags, "invalid_value", file, path+".timeout_seconds", "timeout_seconds must be between 0 and 3600")
		}
		adapters := map[string]struct{}{}
		for j, adapter := range job.RequiredAdapters {
			adapterPath := fmt.Sprintf("%s.required_adapters[%d]", path, j)
			if strings.TrimSpace(adapter) == "" {
				addDiag(diags, "invalid_value", file, adapterPath, "adapter name must not be empty")
			}
			if _, exists := adapters[adapter]; exists {
				addDiag(diags, "duplicate_value", file, adapterPath, fmt.Sprintf("duplicate adapter %q", adapter))
			}
			adapters[adapter] = struct{}{}
		}
	}
	return true
}

func validateMarkdownTemplates(files map[string][]byte, diags *[]Diagnostic) (map[string]string, string) {
	issueTemplates := map[string]string{}

	if data, exists := files["templates/pr.md"]; !exists {
		addDiag(diags, "missing_file", "templates/pr.md", "", "required configuration file is missing")
	} else if !utf8.Valid(data) || strings.TrimSpace(string(data)) == "" {
		addDiag(diags, "invalid_value", "templates/pr.md", "", "PR template must be non-empty UTF-8 text")
	}

	issueTemplatePaths := make([]string, 0)
	for path := range files {
		if strings.HasPrefix(path, "templates/issue/") {
			issueTemplatePaths = append(issueTemplatePaths, path)
		}
	}
	sort.Strings(issueTemplatePaths)
	foundDefault := false
	for _, path := range issueTemplatePaths {
		name := strings.TrimPrefix(path, "templates/issue/")
		if !markdownTemplateFile.MatchString(name) {
			addDiag(diags, "invalid_pattern", path, "", "issue template file must match ^[a-z0-9]+(?:-[a-z0-9]+)*\\.md$")
			continue
		}
		data := files[path]
		if !utf8.Valid(data) || strings.TrimSpace(string(data)) == "" {
			addDiag(diags, "invalid_value", path, "", "issue template must be non-empty UTF-8 text")
			continue
		}
		if name == "default.md" {
			foundDefault = true
		}
		issueTemplates[strings.TrimSuffix(name, ".md")] = string(data)
	}
	if !foundDefault {
		addDiag(diags, "missing_file", "templates/issue/default.md", "", "required configuration file is missing")
	}
	prTemplate := ""
	if data, exists := files["templates/pr.md"]; exists && utf8.Valid(data) {
		prTemplate = string(data)
	}
	return issueTemplates, prTemplate
}

func sortDiagnostics(diags []Diagnostic) []Diagnostic {
	if len(diags) == 0 {
		return []Diagnostic{}
	}
	seen := map[Diagnostic]struct{}{}
	unique := make([]Diagnostic, 0, len(diags))
	for _, diag := range diags {
		if _, exists := seen[diag]; exists {
			continue
		}
		seen[diag] = struct{}{}
		unique = append(unique, diag)
	}
	rank := make(map[string]int, len(RequiredFiles))
	for i, file := range RequiredFiles {
		rank[file] = i
	}
	fileRank := func(file string) int {
		if value, ok := rank[file]; ok {
			return value
		}
		return len(RequiredFiles)
	}
	sort.SliceStable(unique, func(i, j int) bool {
		left, right := unique[i], unique[j]
		leftRank, rightRank := fileRank(left.File), fileRank(right.File)
		if leftRank != rightRank {
			return leftRank < rightRank
		}
		if left.File != right.File {
			return left.File < right.File
		}
		if left.Path != right.Path {
			return left.Path < right.Path
		}
		if left.Code != right.Code {
			return left.Code < right.Code
		}
		return left.Message < right.Message
	})
	return unique
}

func stringInSlice(value string, values []string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

func stringSliceValue(value any) ([]string, bool) {
	switch typed := value.(type) {
	case []string:
		return typed, true
	case []any:
		values := make([]string, 0, len(typed))
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			values = append(values, text)
		}
		return values, true
	default:
		return nil, false
	}
}
