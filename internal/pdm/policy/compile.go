package policy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Compile validates all config files and builds the canonical compiled policy.
// It returns zero CompiledPolicy and an invalid result when diagnostics exist.
func Compile(files map[string][]byte) (CompiledPolicy, ValidationResult) {
	parsed, diags := parseAndValidate(files)
	result := ValidationResult{Valid: len(diags) == 0, Diagnostics: sortDiagnostics(diags)}
	if !result.Valid {
		return CompiledPolicy{}, result
	}

	teams := append([]Team{}, parsed.teams.Teams...)
	permissions := append([]string{}, parsed.roles.Permissions...)
	roles := make(map[string]Role, len(parsed.roles.Roles))
	for name, role := range parsed.roles.Roles {
		roles[name] = Role{Permissions: append([]string{}, role.Permissions...)}
	}
	labels := append([]string{}, parsed.workItemMetadata.Labels...)
	rules := append([]NotificationRule{}, parsed.notifications.Rules...)
	if rules == nil {
		rules = []NotificationRule{}
	}
	issueTemplates := make(map[string]string, len(parsed.issueTemplates))
	for name, content := range parsed.issueTemplates {
		issueTemplates[name] = content
	}
	var approval *ApprovalPolicy
	if parsed.repoWorkflow.Approval != nil {
		approval = cloneApprovalPolicy(parsed.repoWorkflow.Approval)
	}
	repoRules := append([]RepoWorkflowRule{}, parsed.repoWorkflow.Rules...)
	if repoRules == nil {
		repoRules = []RepoWorkflowRule{}
	}
	issueRules := append([]IssuePRWorkflowRule{}, parsed.issuesWorkflow.Rules...)
	if issueRules == nil {
		issueRules = []IssuePRWorkflowRule{}
	}
	excludePaths := append([]string{}, parsed.lockPolicy.ExcludePaths...)

	policy := CompiledPolicy{
		SchemaVersion: CompiledSchemaVersion,
		RBAC: RBACPolicy{
			Teams:       teams,
			Permissions: permissions,
			Roles:       roles,
		},
		Metadata: MetadataPolicy{
			Repo: RepoMetadata{Fields: append([]FieldSchema{}, parsed.repoMetadata.Fields...)},
			WorkItems: WorkItemMetadata{
				Fields:     append([]FieldSchema{}, parsed.workItemMetadata.Fields...),
				IssueTypes: append([]IssueType{}, parsed.workItemMetadata.IssueTypes...),
				Labels:     labels,
			},
		},
		Workflows: WorkflowPolicy{
			Approval:               approval,
			RepoLifecycle:          repoRules,
			RepoLifecycleNarrowing: deriveRepoLifecycleNarrowing(repoRules),
			IssuesPR:               issueRules,
		},
		Notifications: NotificationPolicy{
			DebounceSeconds: *parsed.notifications.DebounceSeconds,
			Rules:           rules,
		},
		LockPolicy: LockPolicyCompiled{
			LeaseHours:               parsed.lockPolicy.LeaseHours,
			HeartbeatIntervalMinutes: *parsed.lockPolicy.HeartbeatIntervalMinutes,
			ExcludePaths:             excludePaths,
			ForceUnlock:              parsed.lockPolicy.ForceUnlock,
			Transfer:                 parsed.lockPolicy.Transfer,
		},
		Templates: TemplatesPolicy{
			CI:    JobTemplateContent{Jobs: append([]JobTemplateEntry{}, parsed.ciTemplate.Jobs...)},
			Issue: issueTemplates,
			PR:    parsed.prTemplate,
		},
	}
	return policy, result
}

func cloneApprovalPolicy(source *ApprovalPolicy) *ApprovalPolicy {
	if source == nil {
		return nil
	}
	cloned := &ApprovalPolicy{Team: source.Team}
	if source.Needed != nil {
		value := *source.Needed
		cloned.Needed = &value
	}
	if source.AskAgain != nil {
		value := *source.AskAgain
		cloned.AskAgain = &value
	}
	return cloned
}

// MarshalCompiled returns the canonical JSON encoding of a compiled policy.
func MarshalCompiled(policy CompiledPolicy) ([]byte, error) {
	return json.Marshal(policy)
}

// Validate checks a config snapshot and returns sorted diagnostics without
// building a compiled snapshot.
func Validate(files map[string][]byte) ValidationResult {
	_, result := Compile(files)
	return result
}

// SortDiagnostics deduplicates and deterministically orders diagnostics using
// the same ordering as Compile. Service compile protections append extra
// diagnostics and use this helper to keep result ordering stable.
func SortDiagnostics(diags []Diagnostic) []Diagnostic {
	return sortDiagnostics(diags)
}

func deriveRepoLifecycleNarrowing(rules []RepoWorkflowRule) RepoLifecycleNarrowing {
	readOnlyStates := map[string]struct{}{}
	hiddenTeams := map[string]map[string]struct{}{}
	for _, rule := range rules {
		states := make([]string, 0)
		readOnly := false
		teams := make([]string, 0)
		for _, action := range rule.Actions {
			switch action.Type {
			case "set-repo-metadata":
				if action.Field == "status" {
					if value, ok := action.Value.(string); ok && value != "" {
						states = append(states, value)
					}
				}
			case "set-repo-readonly":
				readOnly = true
			case "hide-repo-from-teams":
				teams = append(teams, action.Teams...)
			}
		}
		for _, state := range states {
			if readOnly {
				readOnlyStates[state] = struct{}{}
			}
			if len(teams) > 0 {
				if hiddenTeams[state] == nil {
					hiddenTeams[state] = map[string]struct{}{}
				}
				for _, team := range teams {
					hiddenTeams[state][team] = struct{}{}
				}
			}
		}
	}
	statesSorted := make([]string, 0, len(readOnlyStates))
	for state := range readOnlyStates {
		statesSorted = append(statesSorted, state)
	}
	sort.Strings(statesSorted)
	hidden := make(map[string][]string, len(hiddenTeams))
	for state, set := range hiddenTeams {
		teams := make([]string, 0, len(set))
		for team := range set {
			teams = append(teams, team)
		}
		sort.Strings(teams)
		hidden[state] = teams
	}
	return RepoLifecycleNarrowing{
		ReadOnlyStates:     statesSorted,
		HiddenTeamsByState: hidden,
	}
}

func parseAndValidate(files map[string][]byte) (parsedConfig, []Diagnostic) {
	var parsed parsedConfig
	var diags []Diagnostic
	var ok bool

	parsed.teams = &TeamCatalog{}
	ok = decodeFile(files, "rbac/teams.yaml", parsed.teams, &diags)
	teamsValid := ok && validateTeamCatalog(parsed.teams, &diags)

	parsed.roles = &RolePolicy{}
	ok = decodeFile(files, "rbac/roles.yaml", parsed.roles, &diags)
	rolesValid := ok && validateRolePolicy(parsed.roles, &diags)

	parsed.repoMetadata = &RepoMetadataSchema{}
	ok = decodeFile(files, "metadata/repo.yaml", parsed.repoMetadata, &diags)
	repoMetadataValid := ok && validateRepoMetadata(parsed.repoMetadata, &diags)

	parsed.workItemMetadata = &WorkItemMetadataSchema{}
	ok = decodeFile(files, "metadata/issues-pr.yaml", parsed.workItemMetadata, &diags)
	workItemMetadataValid := ok && validateWorkItemMetadata(parsed.workItemMetadata, &diags)

	teamSet := map[string]struct{}{}
	if teamsValid {
		for _, team := range parsed.teams.Teams {
			teamSet[team.Slug] = struct{}{}
		}
	}
	permissionSet := map[string]struct{}{}
	if rolesValid {
		for _, permission := range parsed.roles.Permissions {
			permissionSet[permission] = struct{}{}
		}
	}
	repoFieldMap := map[string]FieldSchema{}
	if repoMetadataValid {
		for _, field := range parsed.repoMetadata.Fields {
			repoFieldMap[field.Key] = field
		}
	}
	workItemFieldMap := map[string]FieldSchema{}
	issueTypeSet := map[string]struct{}{}
	if workItemMetadataValid {
		for _, field := range parsed.workItemMetadata.Fields {
			workItemFieldMap[field.Key] = field
		}
		for _, issueType := range parsed.workItemMetadata.IssueTypes {
			issueTypeSet[issueType.Slug] = struct{}{}
		}
	}

	if len(teamSet) > 0 {
		if repoMetadataValid {
			for i, field := range parsed.repoMetadata.Fields {
				validateTeamDefault(field, "metadata/repo.yaml", fmt.Sprintf("fields[%d].default", i), teamSet, &diags)
			}
		}
		if workItemMetadataValid {
			for i, field := range parsed.workItemMetadata.Fields {
				validateTeamDefault(field, "metadata/issues-pr.yaml", fmt.Sprintf("fields[%d].default", i), teamSet, &diags)
			}
		}
	}

	if teamsValid && rolesValid {
		for i, team := range parsed.teams.Teams {
			if team.Role != "" {
				if _, exists := parsed.roles.Roles[team.Role]; !exists {
					addDiag(&diags, "unknown_reference", "rbac/teams.yaml", fmt.Sprintf("teams[%d].role", i),
						fmt.Sprintf("role %q is not defined in rbac/roles.yaml", team.Role))
				}
			}
		}
	}

	parsed.repoWorkflow = &RepoWorkflow{}
	ok = decodeFile(files, "workflows/repo-lifecycle.yaml", parsed.repoWorkflow, &diags)
	if ok {
		validateRepoWorkflowApprovalYAML(files["workflows/repo-lifecycle.yaml"], &diags)
		validateRepoWorkflow(parsed.repoWorkflow, repoFieldMap, teamSet, &diags)
	}

	parsed.issuesWorkflow = &IssuePRWorkflow{}
	ok = decodeFile(files, "workflows/issues-pr.yaml", parsed.issuesWorkflow, &diags)
	if ok {
		validateIssuePRWorkflow(parsed.issuesWorkflow, workItemFieldMap, issueTypeSet, teamSet, &diags)
	}

	parsed.notifications = &NotificationRules{}
	ok = decodeFile(files, "notifications/rules.yaml", parsed.notifications, &diags)
	if ok {
		validateNotificationRules(parsed.notifications, teamSet, &diags)
	}

	parsed.lockPolicy = &LockPolicy{}
	ok = decodeFile(files, "policies/lock.yaml", parsed.lockPolicy, &diags)
	if ok {
		validateLockPolicy(parsed.lockPolicy, permissionSet, &diags)
	}

	parsed.ciTemplate = &JobTemplate{}
	ok = decodeFile(files, "templates/ci.yaml", parsed.ciTemplate, &diags)
	if ok {
		validateJobTemplate(parsed.ciTemplate, &diags)
	}

	parsed.issueTemplates, parsed.prTemplate = validateMarkdownTemplates(files, &diags)

	return parsed, diags
}

type parsedConfig struct {
	teams            *TeamCatalog
	roles            *RolePolicy
	repoMetadata     *RepoMetadataSchema
	workItemMetadata *WorkItemMetadataSchema
	repoWorkflow     *RepoWorkflow
	issuesWorkflow   *IssuePRWorkflow
	notifications    *NotificationRules
	lockPolicy       *LockPolicy
	ciTemplate       *JobTemplate
	issueTemplates   map[string]string
	prTemplate       string
}

func decodeFile(files map[string][]byte, path string, dst any, diags *[]Diagnostic) bool {
	data, exists := files[path]
	if !exists {
		addDiag(diags, "missing_file", path, "", "required configuration file is missing")
		return false
	}
	if !utf8.Valid(data) {
		addDiag(diags, "invalid_yaml", path, "", "file is not valid UTF-8")
		return false
	}
	if strings.TrimSpace(string(data)) == "" {
		addDiag(diags, "invalid_yaml", path, "", "file is empty")
		return false
	}

	rootDecoder := yaml.NewDecoder(bytes.NewReader(data))
	var root yaml.Node
	if err := rootDecoder.Decode(&root); err != nil {
		addDiag(diags, "invalid_yaml", path, "", normalizeYAMLError(err))
		return false
	}
	var extra yaml.Node
	if err := rootDecoder.Decode(&extra); err == nil {
		addDiag(diags, "invalid_yaml", path, "", "multiple YAML documents are not allowed")
		return false
	}
	if dupPath, dupKey := findDuplicateMappingKey(&root, ""); dupPath != "" {
		addDiag(diags, "duplicate_key", path, dupPath, fmt.Sprintf("duplicate mapping key %q", dupKey))
		return false
	}
	linePaths := map[int]string{}
	collectLinePaths(&root, "", linePaths)

	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(dst); err != nil {
		var typeErr *yaml.TypeError
		if errorsAsTypeError(err, &typeErr) {
			for _, raw := range typeErr.Errors {
				*diags = append(*diags, diagnosticFromYAMLError(path, raw, linePaths))
			}
		} else {
			*diags = append(*diags, diagnosticFromYAMLError(path, normalizeYAMLError(err), linePaths))
		}
		return false
	}
	return true
}

func errorsAsTypeError(err error, target **yaml.TypeError) bool {
	typeErr, ok := err.(*yaml.TypeError)
	if ok {
		*target = typeErr
	}
	return ok
}

func normalizeYAMLError(err error) string {
	message := strings.TrimSpace(err.Error())
	message = strings.TrimPrefix(message, "yaml: ")
	message = strings.TrimPrefix(message, "unmarshal errors:\n  ")
	return message
}

func diagnosticFromYAMLError(file, raw string, linePaths map[int]string) Diagnostic {
	message := strings.TrimSpace(raw)
	line := extractErrorLine(message)
	path := linePaths[line]
	message = strings.TrimPrefix(message, "yaml: ")
	message = strings.TrimPrefix(message, "line "+fmt.Sprint(line)+": ")
	message = strings.TrimPrefix(message, "yaml: line "+fmt.Sprint(line)+": ")

	code := "invalid_yaml"
	if strings.Contains(message, "not found in type") {
		code = "unknown_field"
		if field := extractFieldName(message); field != "" {
			if path == "" {
				path = field
			}
		}
	} else if strings.Contains(message, "cannot unmarshal") || strings.Contains(message, "cannot decode") {
		code = "invalid_value"
	}
	return Diagnostic{Code: code, File: file, Path: path, Message: message}
}

func extractErrorLine(message string) int {
	if !strings.HasPrefix(message, "line ") {
		if idx := strings.Index(message, "line "); idx >= 0 {
			message = message[idx:]
		} else {
			return 0
		}
	}
	message = strings.TrimPrefix(message, "line ")
	var line int
	_, _ = fmt.Sscanf(message, "%d", &line)
	return line
}

func extractFieldName(message string) string {
	start := strings.Index(message, "field ")
	if start < 0 {
		return ""
	}
	rest := message[start+len("field "):]
	end := strings.Index(rest, " ")
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func findDuplicateMappingKey(node *yaml.Node, prefix string) (string, string) {
	if node == nil {
		return "", ""
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			if path, key := findDuplicateMappingKey(child, prefix); path != "" {
				return path, key
			}
		}
	case yaml.MappingNode:
		seen := map[string]struct{}{}
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i].Value
			path := joinPolicyPath(prefix, key)
			if _, ok := seen[key]; ok {
				return path, key
			}
			seen[key] = struct{}{}
			if dupPath, dupKey := findDuplicateMappingKey(node.Content[i+1], path); dupPath != "" {
				return dupPath, dupKey
			}
		}
	case yaml.SequenceNode:
		for i, child := range node.Content {
			path := fmt.Sprintf("%s[%d]", prefix, i)
			if dupPath, dupKey := findDuplicateMappingKey(child, path); dupPath != "" {
				return dupPath, dupKey
			}
		}
	}
	return "", ""
}

func collectLinePaths(node *yaml.Node, prefix string, out map[int]string) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			collectLinePaths(child, prefix, out)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			keyNode := node.Content[i]
			valueNode := node.Content[i+1]
			path := joinPolicyPath(prefix, keyNode.Value)
			out[keyNode.Line] = path
			out[valueNode.Line] = path
			collectLinePaths(valueNode, path, out)
		}
	case yaml.SequenceNode:
		for i, child := range node.Content {
			path := fmt.Sprintf("%s[%d]", prefix, i)
			out[child.Line] = path
			collectLinePaths(child, path, out)
		}
	}
}

func joinPolicyPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func addDiag(diags *[]Diagnostic, code, file, path, message string) {
	*diags = append(*diags, Diagnostic{Code: code, File: file, Path: path, Message: message})
}

func validateTeamDefault(field FieldSchema, file, path string, teams map[string]struct{}, diags *[]Diagnostic) {
	if field.Type != "team" || field.Default == nil {
		return
	}
	value, ok := field.Default.(string)
	if !ok || strings.TrimSpace(value) == "" {
		return
	}
	if _, exists := teams[value]; !exists {
		addDiag(diags, "unknown_reference", file, path,
			fmt.Sprintf("team %q is not defined in rbac/teams.yaml", value))
	}
}
