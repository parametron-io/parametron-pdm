package audit

import (
	"encoding/json"
	"sort"
)

const (
	GroupUsers    = "users"
	GroupProjects = "projects"
	GroupServer   = "server"
)

// ActionGroup returns the admin activity group for an audit action. An empty
// return means the action is not in the fixed activity contract.
func ActionGroup(action string) string {
	return actionGroups[action]
}

// ActionDetailKeys returns the fixed list of metadata keys exposed in admin
// activity details for an action. The second result is false when the action is
// not in the fixed contract (its details are empty).
func ActionDetailKeys(action string) ([]string, bool) {
	keys, ok := actionDetailKeys[action]
	return keys, ok
}

// FilterActivityDetails returns only the allowed metadata keys for an action.
// Unknown actions always return an empty object.
func FilterActivityDetails(action string, raw json.RawMessage) map[string]any {
	details := map[string]any{}
	allowed, ok := actionDetailKeys[action]
	if !ok || len(allowed) == 0 || len(raw) == 0 {
		return details
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return details
	}
	for _, key := range allowed {
		value, present := decoded[key]
		if !present {
			continue
		}
		var unpacked any
		if err := json.Unmarshal(value, &unpacked); err != nil {
			continue
		}
		details[key] = unpacked
	}
	return details
}

var actionGroups = map[string]string{
	"auth.api_token_created":     GroupUsers,
	"auth.api_token_revoked":     GroupUsers,
	"auth.bootstrap_disabled":    GroupUsers,
	"auth.bootstrap_initialized": GroupUsers,
	"auth.bootstrap_rotated":     GroupUsers,
	"auth.login_failed":          GroupUsers,
	"auth.login_paused":          GroupUsers,
	"auth.login_succeeded":       GroupUsers,
	"auth.logout":                GroupUsers,
	"auth.password_changed":      GroupUsers,
	"auth.user_created":          GroupUsers,
	"auth.user_disabled":         GroupUsers,
	"auth.user_enabled":          GroupUsers,
	"auth.user_password_reset":   GroupUsers,
	"auth.user_signed_out":       GroupUsers,
	"auth.user_updated":          GroupUsers,

	"project.archived":             GroupProjects,
	"project.created":              GroupProjects,
	"project.deleted":              GroupProjects,
	"project.quota_rejected":       GroupProjects,
	"project.quota_updated":        GroupProjects,
	"project.team_members_updated": GroupProjects,
	"project.unarchived":           GroupProjects,
	"project.updated":              GroupProjects,
	"policy_compiled":              GroupProjects,
	"policy_compile_failed":        GroupProjects,

	"repo.archived":                 GroupProjects,
	"repo.branch_created":           GroupProjects,
	"repo.branch_deleted":           GroupProjects,
	"repo.checkin":                  GroupProjects,
	"repo.created":                  GroupProjects,
	"repo.deleted":                  GroupProjects,
	"repo.dependency_graph_updated": GroupProjects,
	"repo.first_checkin":            GroupProjects,
	"repo.forked":                   GroupProjects,
	"repo.lock_acquired":            GroupProjects,
	"repo.lock_expired":             GroupProjects,
	"repo.lock_force_unlocked":      GroupProjects,
	"repo.lock_released":            GroupProjects,
	"repo.lock_transferred":         GroupProjects,
	"repo.metadata_changed":         GroupProjects,
	"repo.sync_conflict":            GroupProjects,
	"repo.synced":                   GroupProjects,
	"repo.sync_stale":               GroupProjects,
	"repo.unarchived":               GroupProjects,
	"repo.updated":                  GroupProjects,

	"job.canceled":  GroupProjects,
	"job.completed": GroupProjects,
	"job.failed":    GroupProjects,
	"job.picked":    GroupProjects,
	"job.queued":    GroupProjects,
	"job.requeued":  GroupProjects,

	"issue.opened":               GroupProjects,
	"issue.comment_added":        GroupProjects,
	"issue.relation_added":       GroupProjects,
	"issue.relation_removed":     GroupProjects,
	"issue.linked_paths_updated": GroupProjects,
	"issue.title_changed":        GroupProjects,
	"issue.body_edited":          GroupProjects,
	"issue.checklist_toggled":    GroupProjects,
	"issue.field_changed":        GroupProjects,
	"issue.closed":               GroupProjects,
	"issue.reopened":             GroupProjects,
	"issue.reviewer_assigned":    GroupProjects,
	"issue.attachment_added":     GroupProjects,
	"issue.attachment_deleted":   GroupProjects,
	"issue.sub_issues_completed": GroupProjects,

	"pr.opened":            GroupProjects,
	"pr.review_requested":  GroupProjects,
	"pr.review_submitted":  GroupProjects,
	"pr.approved":          GroupProjects,
	"pr.changes_requested": GroupProjects,
	"pr.merged":            GroupProjects,
	"pr.ci_completed":      GroupProjects,
	"pr.title_changed":     GroupProjects,
	"pr.body_edited":       GroupProjects,
	"pr.checklist_toggled": GroupProjects,
	"pr.field_changed":     GroupProjects,
	"pr.closed":            GroupProjects,
	"pr.reopened":          GroupProjects,
	"pr.reviewer_assigned": GroupProjects,

	"workflow.guard_failed":          GroupProjects,
	"workflow.rule_applied":          GroupProjects,
	"record_package.ingested":        GroupProjects,
	"record_package.rejected":        GroupProjects,
	"webhook_endpoint.created":       GroupProjects,
	"webhook_endpoint.updated":       GroupProjects,
	"webhook_endpoint.deleted":       GroupProjects,
	"notification.delivery_failed":   GroupProjects,
	"notification.dispatched":        GroupProjects,
	"notification.email_delivered":   GroupProjects,
	"notification.email_failed":      GroupProjects,
	"notification.failed":            GroupProjects,
	"notification.webhook_delivered": GroupProjects,
	"notification.webhook_failed":    GroupProjects,

	"runner.check_requested":    GroupServer,
	"runner.credential_issued":  GroupServer,
	"runner.credential_revoked": GroupServer,
	"runner.credential_rotated": GroupServer,
	"runner.joined":             GroupServer,
	"runner.join_key_created":   GroupServer,
	"runner.offline":            GroupServer,
	"runner.online":             GroupServer,
	"runner.registered":         GroupServer,
	"runner.revoked":            GroupServer,
	"runner.stale":              GroupServer,
	"runner.updated":            GroupServer,
	"server.email_tested":       GroupServer,
	"server.logo_deleted":       GroupServer,
	"server.webhook_created":    GroupServer,
	"server.webhook_updated":    GroupServer,
	"server.webhook_deleted":    GroupServer,
	"server.webhook_delivered":  GroupServer,
	"server.webhook_failed":     GroupServer,
	"server.logo_updated":       GroupServer,
	"server.settings_updated":   GroupServer,
	"server.storage_tested":     GroupServer,
	"setup.completed":           GroupServer,
	"backup.created":            GroupServer,
	"backup.failed":             GroupServer,
	"check_files.damaged":       GroupServer,
	"restore.completed":         GroupServer,
	"restore.failed":            GroupServer,
}

var actionDetailKeys = map[string][]string{
	"auth.api_token_created":     {"tokenId", "userId", "name", "expiresAt"},
	"auth.api_token_revoked":     {"tokenId", "userId", "name", "via"},
	"auth.bootstrap_disabled":    {"disabledBy"},
	"auth.bootstrap_initialized": {"initializedBy"},
	"auth.bootstrap_rotated":     {"rotatedBy"},
	"auth.login_failed":          {"username", "userId", "reason"},
	"auth.login_paused":          {"username", "userId"},
	"auth.login_succeeded":       {"userId", "username", "sessionId", "expiresAt"},
	"auth.logout":                {"userId", "sessionId"},
	"auth.password_changed":      {"userId", "username", "revokedSessions", "revokedApiTokens"},
	"auth.user_created":          {"userId", "username", "isInstanceAdmin", "role"},
	"auth.user_disabled":         {"userId", "username", "disabled", "revokedSessions", "revokedApiTokens", "releasedLocks"},
	"auth.user_enabled":          {"userId", "username", "disabled", "releasedLocks"},
	"auth.user_password_reset":   {"userId", "username", "revokedSessions", "revokedApiTokens"},
	"auth.user_signed_out":       {"userId", "username", "revokedSessions", "revokedApiTokens"},
	"auth.user_updated":          {"userId", "username", "oldUsername", "changedUsername", "oldEmail", "changedEmail", "oldRole", "role", "projectLimitOwn", "projectLimit"},

	"project.archived":             {"projectId", "slug"},
	"project.created":              {"projectId", "slug", "visibility", "ownerId"},
	"project.deleted":              {"projectId", "oldSlug", "oldName", "newSlug", "deletedAt", "repositories", "forkReferences", "syncPlans", "forced", "retention"},
	"project.quota_rejected":       {"projectId", "repoId", "limitBytes", "usedBytes", "reservedBytes", "requestedBytes", "projectedBytes", "operation"},
	"project.quota_updated":        {"oldStorageQuotaBytes", "newStorageQuotaBytes", "usedBytes"},
	"project.team_members_updated": {"teamSlug", "userIds", "added", "removed"},
	"project.unarchived":           {"projectId", "slug"},
	"project.updated":              {"projectId", "changes"},
	"policy_compiled":              {"configCommitSha", "policyBlobSha256", "policyBlobBytes"},
	"policy_compile_failed":        {"configCommitSha", "diagnosticCount"},

	"repo.archived":                 {"repoId", "projectId", "slug"},
	"repo.branch_created":           {"branch", "defaultBranch", "startBranch", "startCommitSha"},
	"repo.branch_deleted":           {"branch", "previousHeadCommitSha"},
	"repo.checkin":                  {"commitSha", "baseCommitSha", "branch", "idempotencyKey", "paths"},
	"repo.created":                  {"slug", "projectId", "projectSlug", "visibility", "defaultBranch", "isConfigRepo"},
	"repo.deleted":                  {"repoId", "projectId", "projectDeleted", "oldSlug", "oldName", "newSlug", "deletedAt", "forkReferences", "syncPlans", "forced", "retention"},
	"repo.dependency_graph_updated": {"commitSha", "source", "edgeCount"},
	"repo.first_checkin":            {},
	"repo.forked":                   {"slug", "projectId", "projectSlug", "visibility", "defaultBranch", "forkedFromRepoId", "forkedFromLabel", "forkedFromSha", "provenanceTag", "copiedLfsObjects", "copiedJobs", "copiedArtifacts", "copiedRecordPackages", "copiedRecords", "copiedRawEvidence", "copiedArtifactFiles"},
	"repo.lock_acquired":            {"lockGroupId", "scope", "branch", "paths", "conflictPaths", "append"},
	"repo.lock_expired":             {"path", "ownerId", "lockGroupId", "expiresAt", "reclaimedBy"},
	"repo.lock_force_unlocked":      {"lockGroupId", "paths", "ownerIds"},
	"repo.lock_released":            {"lockGroupId", "lockGroupIds", "paths", "releasedByAdmin", "targetUserId"},
	"repo.lock_transferred":         {"lockId", "path", "lockGroupId", "fromUserId", "toUserId"},
	"repo.metadata_changed":         {"fieldKey", "removed"},
	"repo.sync_conflict":            {"planId", "conflicts"},
	"repo.synced":                   {"planId", "sourceRepoId", "sourceBranch", "targetBranch", "baseSha", "sourceSha", "targetSha", "syncBranch", "syncCommitSha", "snapshotRef", "pullRequestNumber", "resolution", "commitsCount", "copiedLfsObjects", "copiedJobs", "copiedArtifacts", "copiedRecordPackages", "copiedRecords", "copiedRawEvidence", "copiedArtifactFiles"},
	"repo.sync_stale":               {"planId", "reason"},
	"repo.unarchived":               {"repoId", "projectId", "slug"},
	"repo.updated":                  {"repoId", "projectId", "changes"},

	"job.canceled":  {"jobId", "previousStatus", "workflowName", "executor", "reason", "runnerId"},
	"job.completed": {"jobId", "status", "artifactCount", "workflowName", "executor", "commitSha", "exitCode", "failureCode"},
	"job.failed":    {"jobId", "previousStatus", "reason", "workflowName", "executor", "previousAttemptCount", "recovered", "runnerId"},
	"job.picked":    {"jobId", "runnerId", "commitSha", "workflowName", "executor"},
	"job.queued":    {"jobId", "commitSha", "branch", "workflowName", "executor", "jobDefinition", "requiredCapabilities", "triggerEvent"},
	"job.requeued":  {"jobId", "previousStatus", "previousAttemptCount", "attemptCount", "workflowName", "executor", "reason", "runnerId", "recovered"},

	"issue.opened":               {"workItemId", "number", "kind", "issueTypeSlug", "title", "state", "labels", "fieldKeys", "sourceBranch", "targetBranch", "headSha"},
	"issue.comment_added":        {"workItemId", "number", "commentId"},
	"issue.relation_added":       {"relationId", "relationType", "srcItemId", "dstItemId", "srcNumber", "dstNumber"},
	"issue.relation_removed":     {"relationId", "relationType", "srcItemId", "dstItemId", "srcNumber", "dstNumber"},
	"issue.linked_paths_updated": {"workItemId", "number", "paths"},
	"issue.title_changed":        {"workItemId", "number", "oldTitle", "newTitle"},
	"issue.body_edited":          {"workItemId", "number", "oldLength", "newLength"},
	"issue.checklist_toggled":    {"workItemId", "number", "toggledCount", "checkedBefore", "checkedAfter"},
	"issue.field_changed":        {"workItemId", "number", "changedFields", "labels", "source", "rule"},
	"issue.closed":               {"workItemId", "number", "state", "closedAt"},
	"issue.reopened":             {"workItemId", "number", "state"},
	"issue.reviewer_assigned":    {"workItemId", "number", "team", "reviewerUsername", "field", "rule"},
	"issue.attachment_added":     {"workItemId", "number", "attachmentId", "path", "contentType", "sizeBytes"},
	"issue.attachment_deleted":   {"workItemId", "number", "attachmentId", "path", "contentType", "sizeBytes"},
	"issue.sub_issues_completed": {},

	"pr.opened":            {"workItemId", "number", "kind", "title", "state", "labels", "sourceBranch", "targetBranch", "headSha"},
	"pr.review_requested":  {"workItemId", "number", "requestId", "requestedBy", "sourceHead", "dismissedReviewIds", "dismissedCount", "remainingCurrentHeadReviewIds", "remainingCurrentHeadReviewCount"},
	"pr.review_submitted":  {"workItemId", "number", "reviewId", "reviewerId", "reviewStatus", "commitSha", "solePolicyAdminException"},
	"pr.approved":          {"workItemId", "number", "reviewId", "reviewerId", "commitSha", "solePolicyAdminException"},
	"pr.changes_requested": {"workItemId", "number", "reviewId", "reviewerId", "commitSha"},
	"pr.merged":            {"workItemId", "number", "sourceBranch", "targetBranch", "sourceHeadSha", "targetHeadSha", "mergeCommitSha", "mergeType", "conflictResolution", "state", "closedAt", "solePolicyAdminException", "recovered"},
	"pr.ci_completed":      {},
	"pr.title_changed":     {"workItemId", "number", "oldTitle", "newTitle"},
	"pr.body_edited":       {"workItemId", "number", "oldLength", "newLength"},
	"pr.checklist_toggled": {"workItemId", "number", "toggledCount", "checkedBefore", "checkedAfter"},
	"pr.field_changed":     {"workItemId", "number", "changedFields", "labels", "source", "rule"},
	"pr.closed":            {"workItemId", "number", "state", "closedAt"},
	"pr.reopened":          {"workItemId", "number", "state"},
	"pr.reviewer_assigned": {"workItemId", "number", "team", "reviewerUsername", "field", "rule"},

	"workflow.guard_failed":          {"workflow", "event", "rule", "guard", "failedGuards"},
	"workflow.rule_applied":          {"workflow", "rule", "event", "actions", "workItemId", "number", "kind", "reviewerUsername"},
	"record_package.ingested":        {"packageId", "jobId", "packageKey", "schemaVersion", "layoutVersion", "recordCount", "rawEvidenceCount", "artifactFileCount", "commitSha"},
	"record_package.rejected":        {"jobId", "commitSha", "code", "message", "path"},
	"webhook_endpoint.created":       {"endpointId", "slug", "targetType", "enabled", "hasSecret"},
	"webhook_endpoint.updated":       {"endpointId", "slug", "targetType", "changedFields", "enabled", "hasSecret"},
	"webhook_endpoint.deleted":       {"endpointId", "slug", "targetType"},
	"notification.delivery_failed":   {},
	"notification.dispatched":        {},
	"notification.email_delivered":   {},
	"notification.email_failed":      {},
	"notification.failed":            {},
	"notification.webhook_delivered": {},
	"notification.webhook_failed":    {},

	"runner.check_requested":    {"runnerId", "name"},
	"runner.credential_issued":  {"runnerId", "name", "credentialId", "label", "revokedExisting"},
	"runner.credential_revoked": {"runnerId", "name", "revokedCount"},
	"runner.credential_rotated": {"runnerId", "name", "credentialId", "label", "revokedExisting"},
	"runner.joined":             {"runnerId", "credentialId", "name"},
	"runner.join_key_created":   {"runnerId", "name"},
	"runner.offline":            {"runnerId", "name", "previousState", "state", "lastHeartbeatAt"},
	"runner.online":             {"runnerId", "name", "previousState", "state", "lastHeartbeatAt"},
	"runner.registered":         {"runnerId", "name", "engineVersion", "adapters", "capabilities", "licenseSlots", "enrolled"},
	"runner.revoked":            {"runnerId", "name", "previousState", "state", "revokedCredentials"},
	"runner.stale":              {"runnerId", "name", "previousState", "state", "lastHeartbeatAt"},
	"runner.updated":            {"runnerId", "name", "engineVersion", "adapters", "capabilities", "licenseSlots", "enrolled"},
	"server.email_tested":       {"ok", "duration_ms", "error_code", "sent_at"},
	"server.logo_deleted":       {"userId", "username", "changes"},
	"server.webhook_created":    {"webhookId", "name", "events", "enabled", "hasSecret"},
	"server.webhook_updated":    {"webhookId", "name", "changedFields", "enabled", "hasSecret", "events"},
	"server.webhook_deleted":    {"webhookId", "name"},
	"server.webhook_delivered":  {"deliveryId", "webhookId", "name", "eventType", "attemptCount", "statusCode"},
	"server.webhook_failed":     {"deliveryId", "webhookId", "name", "eventType", "attemptCount", "terminal", "failureCode", "error"},
	"server.logo_updated":       {"userId", "username", "changes"},
	"server.settings_updated":   {"userId", "username", "changes"},
	"server.storage_tested":     {"ok", "duration_ms", "error_code"},
	"setup.completed":           {"company", "userId", "username"},
	"backup.created":            {"inventoryHash", "formatVersion"},
	"backup.failed":             {"code"},
	"check_files.damaged":       {"files", "damaged"},
	"restore.completed":         {"inventoryHash", "databaseSha256", "objectCount", "repositoryCount", "forced", "formatVersion"},
	"restore.failed":            {"code"},
}

// SortedActionNames returns all fixed contract action names in stable order for
// tests and documentation checks.
func SortedActionNames() []string {
	names := make([]string, 0, len(actionGroups))
	for name := range actionGroups {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
