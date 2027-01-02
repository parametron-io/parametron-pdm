package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
)

// Version, Commit, and BuiltAt are injected at build time with
// -ldflags "-X parametron/internal/pdm/httpapi.Version=... -X ...Commit=... -X ...BuiltAt=...".
var (
	Version = "dev"
	Commit  = "unknown"
	BuiltAt = ""
)

const (
	maxRequestBodyBytes            = 64 << 20
	defaultObjectUploadIdleTimeout = 60 * time.Second
)

// Config configures the PDM HTTP handler.
type Config struct {
	DB             *storage.DB
	Service        *service.Service
	BootstrapToken string
	RunnerToken    string
	BootstrapUser  model.User
	// TokenAuthenticator optionally resolves non-bootstrap bearer tokens to
	// users for tests or pluggable external identity providers. Built-in
	// session/API-token authentication is resolved by Service; BootstrapToken
	// acts as a legacy/config fallback only until persisted bootstrap state
	// exists.
	TokenAuthenticator func(token string) (model.User, bool)
	// Logger receives structured HTTP request/access logs (defaults to slog.Default).
	Logger *slog.Logger
	// Readiness overrides the readiness dependency check (defaults to DB ping).
	Readiness func(context.Context) error
	// StorageCheck reports storage directory/object-store health for setup verify.
	StorageCheck func(context.Context) error
	// SetupCode is the current in-memory setup code (empty when setup is done).
	SetupCode string
	// Now optionally overrides the clock for setup code lockout tests.
	Now func() time.Time
	// MaxRequestBodyBytes bounds request bodies (defaults to 1 MiB).
	MaxRequestBodyBytes int64
	// RateLimitPerMinute and RateLimitBurst configure per-client-IP token buckets;
	// zero RateLimitPerMinute disables rate limiting.
	RateLimitPerMinute int
	RateLimitBurst     int
	// CORSAllowedOrigins enables exact CORS origin allowlisting (or explicit "*").
	// Requests carrying an unlisted Origin are rejected with 403.
	CORSAllowedOrigins []string
	// DisableRunnerLegacyToken rejects the shared legacy runner token; only
	// per-runner credentials are accepted on runner endpoints.
	DisableRunnerLegacyToken bool
}

// Handler exposes the PDM HTTP API: the single product-facing API entry point
// defined by the System Overview.
type Handler struct {
	db                      *storage.DB
	service                 *service.Service
	bootstrapToken          []byte
	runnerToken             []byte
	bootstrapUser           model.User
	tokenAuthenticator      func(token string) (model.User, bool)
	logger                  *slog.Logger
	readiness               func(context.Context) error
	storageCheck            func(context.Context) error
	setupCodeHash           [32]byte
	setupCodeSet            bool
	setupMu                 sync.Mutex
	setupWrong              int
	setupLockedUntil        time.Time
	setupNow                func() time.Time
	maxRequestBodyBytes     int64
	rateLimiter             *rateLimiter
	allowedOrigins          map[string]struct{}
	allowAllOrigins         bool
	metrics                 *httpMetrics
	disableRunnerLegacy     bool
	objectUploadIdleTimeout time.Duration
}

type actorContextKey struct{}
type tokenContextKey struct{}

// NewHandler builds the PDM HTTP handler.
func NewHandler(cfg Config) http.Handler {
	_, handler := newHandler(cfg)
	return handler
}

func newHandler(cfg Config) (*Handler, http.Handler) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	maxBody := cfg.MaxRequestBodyBytes
	if maxBody <= 0 {
		maxBody = maxRequestBodyBytes
	}
	allowedOrigins := make(map[string]struct{}, len(cfg.CORSAllowedOrigins))
	allowAllOrigins := false
	for _, raw := range cfg.CORSAllowedOrigins {
		origin := strings.TrimSpace(raw)
		if origin == "*" {
			allowAllOrigins = true
			continue
		}
		if origin != "" {
			allowedOrigins[origin] = struct{}{}
		}
	}
	h := &Handler{
		db:                      cfg.DB,
		service:                 cfg.Service,
		bootstrapToken:          []byte(cfg.BootstrapToken),
		runnerToken:             []byte(cfg.RunnerToken),
		bootstrapUser:           cfg.BootstrapUser,
		tokenAuthenticator:      cfg.TokenAuthenticator,
		logger:                  logger,
		readiness:               cfg.Readiness,
		storageCheck:            cfg.StorageCheck,
		setupNow:                cfg.Now,
		maxRequestBodyBytes:     maxBody,
		rateLimiter:             newRateLimiter(cfg.RateLimitPerMinute, cfg.RateLimitBurst),
		allowedOrigins:          allowedOrigins,
		allowAllOrigins:         allowAllOrigins,
		metrics:                 newHTTPMetrics(),
		disableRunnerLegacy:     cfg.DisableRunnerLegacyToken,
		objectUploadIdleTimeout: defaultObjectUploadIdleTimeout,
	}
	if h.setupNow == nil {
		h.setupNow = time.Now
	}
	if normalized := normalizeSetupCode(cfg.SetupCode); normalized != "" {
		h.setupCodeHash = sha256.Sum256([]byte(normalized))
		h.setupCodeSet = true
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.healthz)
	mux.HandleFunc("GET /readyz", h.readyz)
	mux.HandleFunc("GET /metrics", h.metricsHandler)
	mux.HandleFunc("GET /api/v1/setup", h.getSetup)
	mux.HandleFunc("GET /api/v1/setup/logo", h.getSetupLogo)
	mux.HandleFunc("POST /api/v1/setup/verify", h.verifySetup)
	mux.HandleFunc("POST /api/v1/setup", h.completeSetup)
	mux.HandleFunc("POST /api/v1/auth/login", h.login)

	mux.Handle("POST /api/v1/auth/logout", h.authenticate(http.HandlerFunc(h.logout)))
	mux.Handle("GET /api/v1/auth/me", h.authenticate(http.HandlerFunc(h.authMe)))
	mux.Handle("POST /api/v1/auth/password", h.authenticate(http.HandlerFunc(h.changePassword)))
	mux.Handle("POST /api/v1/auth/tokens", h.authenticate(http.HandlerFunc(h.issueAPIToken)))
	mux.Handle("GET /api/v1/auth/tokens", h.authenticate(http.HandlerFunc(h.listAPITokens)))
	mux.Handle("DELETE /api/v1/auth/tokens/{id}", h.authenticate(http.HandlerFunc(h.revokeAPIToken)))
	mux.Handle("POST /api/v1/auth/bootstrap/rotate", h.authenticate(http.HandlerFunc(h.rotateBootstrapToken)))
	mux.Handle("POST /api/v1/auth/bootstrap/disable", h.authenticate(http.HandlerFunc(h.disableBootstrapToken)))
	mux.Handle("POST /api/v1/users", h.authenticate(http.HandlerFunc(h.createUser)))
	mux.Handle("GET /api/v1/users", h.authenticate(http.HandlerFunc(h.listUsers)))
	mux.Handle("GET /api/v1/users/{id}", h.authenticate(http.HandlerFunc(h.getUser)))
	mux.Handle("GET /api/v1/admin/users", h.authenticate(http.HandlerFunc(h.listAdminUsers)))
	mux.Handle("GET /api/v1/admin/users/{id}", h.authenticate(http.HandlerFunc(h.getAdminUser)))
	mux.Handle("POST /api/v1/admin/users", h.authenticate(http.HandlerFunc(h.createAdminUser)))
	mux.Handle("PATCH /api/v1/admin/users/{id}", h.authenticate(http.HandlerFunc(h.updateAdminUser)))
	mux.Handle("POST /api/v1/admin/users/{id}/password", h.authenticate(http.HandlerFunc(h.setAdminUserPassword)))
	mux.Handle("POST /api/v1/admin/users/{id}/sign-out", h.authenticate(http.HandlerFunc(h.signOutAdminUser)))
	mux.Handle("GET /api/v1/admin/projects", h.authenticate(http.HandlerFunc(h.listAdminProjects)))
	mux.Handle("GET /api/v1/admin/jobs", h.authenticate(http.HandlerFunc(h.listAdminJobs)))
	mux.Handle("GET /api/v1/admin/activity", h.authenticate(http.HandlerFunc(h.listAdminActivity)))
	mux.Handle("GET /api/v1/admin/tasks", h.authenticate(http.HandlerFunc(h.listAdminTasks)))
	mux.Handle("POST /api/v1/admin/tasks/{id}/run", h.authenticate(http.HandlerFunc(h.runAdminTask)))
	mux.Handle("PUT /api/v1/admin/tasks/{id}/schedule", h.authenticate(http.HandlerFunc(h.putAdminTaskSchedule)))
	mux.Handle("GET /api/v1/admin/webhooks", h.authenticate(http.HandlerFunc(h.listAdminWebhooks)))
	mux.Handle("POST /api/v1/admin/webhooks", h.authenticate(http.HandlerFunc(h.createAdminWebhook)))
	mux.Handle("PATCH /api/v1/admin/webhooks/{id}", h.authenticate(http.HandlerFunc(h.updateAdminWebhook)))
	mux.Handle("DELETE /api/v1/admin/webhooks/{id}", h.authenticate(http.HandlerFunc(h.deleteAdminWebhook)))
	mux.Handle("POST /api/v1/admin/webhooks/{id}/test", h.authenticate(http.HandlerFunc(h.testAdminWebhook)))
	mux.Handle("GET /api/v1/admin/projects/{project}", h.authenticate(http.HandlerFunc(h.getAdminProject)))
	mux.Handle("PATCH /api/v1/admin/projects/{project}", h.authenticate(http.HandlerFunc(h.updateAdminProject)))
	mux.Handle("POST /api/v1/admin/projects/{project}/repositories/{repo}/release", h.authenticate(http.HandlerFunc(h.releaseAdminProjectRepositoryLocks)))
	mux.Handle("GET /api/v1/admin/server", h.authenticate(http.HandlerFunc(h.getAdminServer)))
	mux.Handle("POST /api/v1/admin/server/storage/test", h.authenticate(http.HandlerFunc(h.testAdminServerStorage)))
	mux.Handle("POST /api/v1/admin/server/email/test", h.authenticate(http.HandlerFunc(h.testAdminServerEmail)))
	mux.Handle("GET /api/v1/admin/settings", h.authenticate(http.HandlerFunc(h.getAdminSettings)))
	mux.Handle("PUT /api/v1/admin/settings", h.authenticate(http.HandlerFunc(h.putAdminSettings)))
	mux.Handle("PUT /api/v1/admin/settings/logo", h.authenticate(http.HandlerFunc(h.putAdminSettingsLogo)))
	mux.Handle("DELETE /api/v1/admin/settings/logo", h.authenticate(http.HandlerFunc(h.deleteAdminSettingsLogo)))
	mux.Handle("POST /api/v1/users/{id}/disable", h.authenticate(http.HandlerFunc(h.disableUser)))
	mux.Handle("POST /api/v1/users/{id}/enable", h.authenticate(http.HandlerFunc(h.enableUser)))
	mux.Handle("GET /api/v1/projects/{project}/users", h.authenticate(http.HandlerFunc(h.listProjectUsers)))

	mux.Handle("POST /api/v1/projects", h.authenticate(http.HandlerFunc(h.createProject)))
	mux.Handle("GET /api/v1/projects", h.authenticate(http.HandlerFunc(h.listProjects)))
	mux.Handle("GET /api/v1/projects/{project}", h.authenticate(http.HandlerFunc(h.getProject)))
	mux.Handle("PATCH /api/v1/projects/{project}", h.authenticate(http.HandlerFunc(h.updateProject)))
	mux.Handle("DELETE /api/v1/projects/{project}", h.authenticate(http.HandlerFunc(h.deleteProject)))
	mux.Handle("POST /api/v1/projects/{project}/archive", h.authenticate(http.HandlerFunc(h.archiveProject)))
	mux.Handle("POST /api/v1/projects/{project}/unarchive", h.authenticate(http.HandlerFunc(h.unarchiveProject)))
	mux.Handle("GET /api/v1/projects/{project}/storage-quota", h.authenticate(http.HandlerFunc(h.getProjectStorageQuota)))
	mux.Handle("PATCH /api/v1/projects/{project}/storage-quota", h.authenticate(http.HandlerFunc(h.patchProjectStorageQuota)))
	mux.Handle("POST /api/v1/projects/{project}/policy/validate", h.authenticate(http.HandlerFunc(h.validateProjectPolicy)))
	mux.Handle("POST /api/v1/projects/{project}/repos", h.authenticate(http.HandlerFunc(h.createRepository)))
	mux.Handle("GET /api/v1/projects/{project}/repos", h.authenticate(http.HandlerFunc(h.listRepositories)))
	mux.Handle("GET /api/v1/projects/{project}/repos/{repo}", h.authenticate(http.HandlerFunc(h.getRepository)))
	mux.Handle("PATCH /api/v1/projects/{project}/repos/{repo}", h.authenticate(http.HandlerFunc(h.updateRepository)))
	mux.Handle("DELETE /api/v1/projects/{project}/repos/{repo}", h.authenticate(http.HandlerFunc(h.deleteRepository)))
	mux.Handle("POST /api/v1/projects/{project}/repos/{repo}/archive", h.authenticate(http.HandlerFunc(h.archiveRepository)))
	mux.Handle("POST /api/v1/projects/{project}/repos/{repo}/unarchive", h.authenticate(http.HandlerFunc(h.unarchiveRepository)))
	mux.Handle("GET /api/v1/projects/{project}/teams", h.authenticate(http.HandlerFunc(h.listProjectTeams)))
	mux.Handle("GET /api/v1/projects/{project}/teams/{team}/members", h.authenticate(http.HandlerFunc(h.listTeamMembers)))
	mux.Handle("GET /api/v1/projects/{project}/settings/approval", h.authenticate(http.HandlerFunc(h.getApprovalSettings)))
	mux.Handle("PUT /api/v1/projects/{project}/settings/approval", h.authenticate(http.HandlerFunc(h.updateApprovalSettings)))
	mux.Handle("PUT /api/v1/projects/{project}/teams/{team}/members", h.authenticate(http.HandlerFunc(h.replaceTeamMembers)))
	mux.Handle("GET /api/v1/notifications", h.authenticate(http.HandlerFunc(h.listNotifications)))
	mux.Handle("POST /api/v1/notifications/read", h.authenticate(http.HandlerFunc(h.markNotificationsRead)))
	mux.Handle("GET /api/v1/notifications/stream", h.authenticate(http.HandlerFunc(h.streamNotifications)))
	mux.Handle("GET /api/v1/repos/{repo}/metadata", h.authenticate(http.HandlerFunc(h.getRepositoryMetadata)))
	mux.Handle("PATCH /api/v1/repos/{repo}/metadata", h.authenticate(http.HandlerFunc(h.patchRepositoryMetadata)))
	mux.Handle("GET /api/v1/repos/{repo}/branches", h.authenticate(http.HandlerFunc(h.listBranches)))
	mux.Handle("POST /api/v1/repos/{repo}/branches", h.authenticate(http.HandlerFunc(h.createBranch)))
	mux.Handle("POST /api/v1/repos/{repo}/fork", h.authenticate(http.HandlerFunc(h.forkRepository)))
	mux.Handle("POST /api/v1/repos/{repo}/sync/preview", h.authenticate(http.HandlerFunc(h.previewRepoSync)))
	mux.Handle("POST /api/v1/repos/{repo}/sync/apply", h.authenticate(http.HandlerFunc(h.applyRepoSync)))
	mux.Handle("GET /api/v1/repos/{repo}/sync/plans/{id}", h.authenticate(http.HandlerFunc(h.getRepoSyncPlan)))
	mux.Handle("GET /api/v1/repos/{repo}/branches/{name...}", h.authenticate(http.HandlerFunc(h.getBranch)))
	mux.Handle("DELETE /api/v1/repos/{repo}/branches/{name...}", h.authenticate(http.HandlerFunc(h.deleteBranch)))
	mux.Handle("GET /api/v1/repos/{repo}/tree", h.authenticate(http.HandlerFunc(h.listRepositoryTree)))
	mux.Handle("GET /api/v1/repos/{repo}/files/{path...}", h.authenticate(http.HandlerFunc(h.getRepositoryFile)))
	mux.Handle("GET /api/v1/repos/{repo}/file-download", h.authenticate(http.HandlerFunc(h.getRepositoryFileDownloadTarget)))
	mux.Handle("GET /api/v1/repos/{repo}/commits", h.authenticate(http.HandlerFunc(h.listRepositoryCommits)))
	mux.Handle("GET /api/v1/repos/{repo}/commits/{sha}", h.authenticate(http.HandlerFunc(h.getRepositoryCommit)))
	mux.Handle("GET /api/v1/repos/{repo}/commits/{sha}/changes", h.authenticate(http.HandlerFunc(h.listRepositoryCommitChanges)))
	mux.Handle("GET /api/v1/repos/{repo}/commits/{sha}/diff", h.authenticate(http.HandlerFunc(h.getRepositoryCommitDiff)))
	mux.Handle("GET /api/v1/repos/{repo}/diff", h.authenticate(http.HandlerFunc(h.compareRepositoryCommits)))
	mux.Handle("GET /api/v1/repos/{repo}/work-items", h.authenticate(http.HandlerFunc(h.listWorkItems)))
	mux.Handle("POST /api/v1/repos/{repo}/work-items", h.authenticate(http.HandlerFunc(h.createWorkItem)))
	mux.Handle("GET /api/v1/repos/{repo}/work-items/{number}", h.authenticate(http.HandlerFunc(h.getWorkItem)))
	mux.Handle("PATCH /api/v1/repos/{repo}/work-items/{number}", h.authenticate(http.HandlerFunc(h.patchWorkItem)))
	mux.Handle("POST /api/v1/repos/{repo}/work-items/{number}/close", h.authenticate(http.HandlerFunc(h.closeWorkItem)))
	mux.Handle("POST /api/v1/repos/{repo}/work-items/{number}/reopen", h.authenticate(http.HandlerFunc(h.reopenWorkItem)))
	mux.Handle("GET /api/v1/repos/{repo}/work-items/{number}/comments", h.authenticate(http.HandlerFunc(h.listWorkItemComments)))
	mux.Handle("POST /api/v1/repos/{repo}/work-items/{number}/comments", h.authenticate(http.HandlerFunc(h.addWorkItemComment)))
	mux.Handle("POST /api/v1/repos/{repo}/work-items/{number}/relations", h.authenticate(http.HandlerFunc(h.addWorkItemRelation)))
	mux.Handle("DELETE /api/v1/repos/{repo}/work-items/{number}/relations/{type}/{target}", h.authenticate(http.HandlerFunc(h.removeWorkItemRelation)))
	mux.Handle("GET /api/v1/repos/{repo}/work-items/{number}/linked-paths", h.authenticate(http.HandlerFunc(h.getWorkItemLinkedPaths)))
	mux.Handle("PUT /api/v1/repos/{repo}/work-items/{number}/linked-paths", h.authenticate(http.HandlerFunc(h.putWorkItemLinkedPaths)))
	mux.Handle("GET /api/v1/repos/{repo}/work-items/{number}/attachments", h.authenticate(http.HandlerFunc(h.listWorkItemAttachments)))
	mux.Handle("POST /api/v1/repos/{repo}/work-items/{number}/attachments", h.authenticate(http.HandlerFunc(h.createWorkItemAttachment)))
	mux.Handle("POST /api/v1/repos/{repo}/work-items/{number}/attachments/upload-target", h.authenticate(http.HandlerFunc(h.createWorkItemAttachmentUploadTarget)))
	mux.Handle("POST /api/v1/repos/{repo}/work-items/{number}/attachments/upload", h.authenticate(http.HandlerFunc(h.createWorkItemAttachmentUploadTarget)))
	mux.Handle("GET /api/v1/repos/{repo}/work-items/{number}/attachments/{id}", h.authenticate(http.HandlerFunc(h.getWorkItemAttachment)))
	mux.Handle("GET /api/v1/repos/{repo}/work-items/{number}/attachments/{id}/download", h.authenticate(http.HandlerFunc(h.getWorkItemAttachmentDownloadTarget)))
	mux.Handle("DELETE /api/v1/repos/{repo}/work-items/{number}/attachments/{id}", h.authenticate(http.HandlerFunc(h.deleteWorkItemAttachment)))
	mux.Handle("GET /api/v1/repos/{repo}/pull-requests", h.authenticate(http.HandlerFunc(h.listPullRequests)))
	mux.Handle("POST /api/v1/repos/{repo}/pull-requests", h.authenticate(http.HandlerFunc(h.createPullRequest)))
	mux.Handle("GET /api/v1/repos/{repo}/pull-requests/{number}", h.authenticate(http.HandlerFunc(h.getPullRequest)))
	mux.Handle("GET /api/v1/repos/{repo}/pull-requests/{number}/diff", h.authenticate(http.HandlerFunc(h.getPullRequestDiff)))
	mux.Handle("GET /api/v1/repos/{repo}/pull-requests/{number}/reviews", h.authenticate(http.HandlerFunc(h.listPullRequestReviews)))
	mux.Handle("POST /api/v1/repos/{repo}/pull-requests/{number}/reviews", h.authenticate(http.HandlerFunc(h.addPullRequestReview)))
	mux.Handle("POST /api/v1/repos/{repo}/pull-requests/{number}/release", h.authenticate(http.HandlerFunc(h.releasePullRequest)))
	mux.Handle("POST /api/v1/repos/{repo}/pull-requests/{number}/request-review", h.authenticate(http.HandlerFunc(h.requestPullRequestReview)))
	mux.Handle("PUT /api/v1/repos/{repo}/dependency-graph", h.authenticate(http.HandlerFunc(h.putDependencyGraph)))
	mux.Handle("GET /api/v1/repos/{repo}/dependency-graph", h.authenticate(http.HandlerFunc(h.getDependencyGraph)))
	mux.Handle("POST /api/v1/repos/{repo}/checkout", h.authenticate(http.HandlerFunc(h.checkout)))
	mux.Handle("POST /api/v1/repos/{repo}/checkout/append", h.authenticate(http.HandlerFunc(h.checkoutAppend)))
	mux.Handle("POST /api/v1/repos/{repo}/checkin", h.authenticate(http.HandlerFunc(h.checkin)))
	mux.Handle("POST /api/v1/repos/{repo}/objects", h.authenticate(http.HandlerFunc(h.createUploadTarget)))
	mux.Handle("GET /api/v1/repos/{repo}/locks", h.authenticate(http.HandlerFunc(h.listLocks)))
	mux.Handle("POST /api/v1/repos/{repo}/locks/heartbeat", h.authenticate(http.HandlerFunc(h.heartbeatLocks)))
	mux.Handle("POST /api/v1/repos/{repo}/locks/{id}/transfer", h.authenticate(http.HandlerFunc(h.transferLock)))
	mux.Handle("DELETE /api/v1/repos/{repo}/locks/{group}", h.authenticate(http.HandlerFunc(h.releaseLockGroup)))
	mux.Handle("POST /api/v1/repos/{repo}/jobs", h.authenticate(http.HandlerFunc(h.createJob)))
	mux.Handle("GET /api/v1/jobs/{id}", h.authenticate(http.HandlerFunc(h.getJob)))
	mux.Handle("POST /api/v1/jobs/{id}/cancel", h.authenticate(http.HandlerFunc(h.cancelJob)))
	mux.Handle("POST /api/v1/jobs/{id}/retry", h.authenticate(http.HandlerFunc(h.retryJob)))
	mux.Handle("POST /api/v1/jobs/{id}/requeue", h.authenticate(http.HandlerFunc(h.retryJob)))
	mux.Handle("GET /api/v1/runners", h.authenticate(http.HandlerFunc(h.listRunners)))
	mux.Handle("POST /api/v1/runners", h.authenticate(http.HandlerFunc(h.enrollRunner)))
	mux.Handle("POST /api/v1/runners/join-keys", h.authenticate(http.HandlerFunc(h.createRunnerJoinKey)))
	mux.Handle("GET /api/v1/runners/{id}", h.authenticate(http.HandlerFunc(h.getRunner)))
	mux.Handle("POST /api/v1/runners/{id}/join-key", h.authenticate(http.HandlerFunc(h.replaceRunnerJoinKey)))
	mux.Handle("POST /api/v1/runners/{id}/check", h.authenticate(http.HandlerFunc(h.requestRunnerCheck)))
	mux.Handle("POST /api/v1/runners/{id}/credentials/rotate", h.authenticate(http.HandlerFunc(h.rotateRunnerCredential)))
	mux.Handle("GET /api/v1/runners/{id}/credentials", h.authenticate(http.HandlerFunc(h.listRunnerCredentials)))
	mux.Handle("DELETE /api/v1/runners/{id}/credentials", h.authenticate(http.HandlerFunc(h.revokeRunnerCredentials)))
	mux.Handle("POST /api/v1/runners/{id}/revoke", h.authenticate(http.HandlerFunc(h.revokeRunner)))
	mux.Handle("GET /api/v1/projects/{project}/audit-events", h.authenticate(http.HandlerFunc(h.listProjectAuditEvents)))
	mux.Handle("GET /api/v1/projects/{project}/audit-events/export", h.authenticate(http.HandlerFunc(h.exportProjectAuditEvents)))
	mux.Handle("GET /api/v1/projects/{project}/notification-outbox", h.authenticate(http.HandlerFunc(h.listProjectNotificationOutbox)))
	mux.Handle("GET /api/v1/projects/{project}/notification-deliveries", h.authenticate(http.HandlerFunc(h.listProjectNotificationDeliveries)))
	mux.Handle("GET /api/v1/projects/{project}/notifications/outbox", h.authenticate(http.HandlerFunc(h.listProjectNotificationOutbox)))
	mux.Handle("GET /api/v1/projects/{project}/notifications/deliveries", h.authenticate(http.HandlerFunc(h.listProjectNotificationDeliveries)))
	mux.Handle("GET /api/v1/projects/{project}/webhooks", h.authenticate(http.HandlerFunc(h.listWebhookEndpoints)))
	mux.Handle("POST /api/v1/projects/{project}/webhooks", h.authenticate(http.HandlerFunc(h.createWebhookEndpoint)))
	mux.Handle("GET /api/v1/projects/{project}/webhooks/{slug}", h.authenticate(http.HandlerFunc(h.getWebhookEndpoint)))
	mux.Handle("PATCH /api/v1/projects/{project}/webhooks/{slug}", h.authenticate(http.HandlerFunc(h.patchWebhookEndpoint)))
	mux.Handle("DELETE /api/v1/projects/{project}/webhooks/{slug}", h.authenticate(http.HandlerFunc(h.deleteWebhookEndpoint)))
	mux.Handle("GET /api/v1/projects/{project}/views/{kind}", h.authenticate(http.HandlerFunc(h.getProjectView)))
	mux.Handle("GET /api/v1/projects/{project}/views/{kind}/{view}", h.authenticate(http.HandlerFunc(h.getProjectView)))
	mux.Handle("GET /api/v1/projects/{project}/records", h.authenticate(http.HandlerFunc(h.listProjectRecords)))
	mux.Handle("GET /api/v1/repos/{repo}/records", h.authenticate(http.HandlerFunc(h.listRepositoryRecords)))
	mux.Handle("GET /api/v1/repos/{repo}/records/{id}", h.authenticate(http.HandlerFunc(h.getRepositoryRecord)))
	mux.Handle("GET /api/v1/repos/{repo}/record-packages", h.authenticate(http.HandlerFunc(h.listRepositoryRecordPackages)))
	mux.Handle("GET /api/v1/repos/{repo}/record-packages/{id}", h.authenticate(http.HandlerFunc(h.getRepositoryRecordPackage)))
	mux.Handle("GET /api/v1/jobs/{id}/record-package", h.authenticate(http.HandlerFunc(h.getJobRecordPackage)))
	mux.HandleFunc("POST /api/v1/runner/join", h.joinRunner)
	mux.Handle("POST /api/v1/runner/register", h.authenticateRunner(http.HandlerFunc(h.registerRunner)))
	mux.Handle("POST /api/v1/runner/heartbeat", h.authenticateRunner(http.HandlerFunc(h.heartbeatRunner)))
	mux.Handle("POST /api/v1/runner/tasks/pick", h.authenticateRunner(http.HandlerFunc(h.pickTask)))
	mux.Handle("POST /api/v1/runner/jobs/{id}/objects", http.HandlerFunc(h.createRunnerArtifactUploadTarget))
	mux.Handle("POST /api/v1/runner/jobs/{id}/complete", http.HandlerFunc(h.completeRunnerJob))
	mux.HandleFunc("PUT /api/v1/objects/{sha256}", h.putObject)
	mux.HandleFunc("GET /api/v1/objects/{sha256}", h.getObject)

	routeResolver := func(r *http.Request) string {
		_, pattern := mux.Handler(r)
		if pattern == "" {
			return "unmatched"
		}
		if index := strings.Index(pattern, " "); index >= 0 {
			pattern = pattern[index+1:]
		}
		if pattern == "" {
			return "unmatched"
		}
		return pattern
	}
	var handler http.Handler = mux
	handler = h.withRecovery(handler)
	handler = h.withBodyLimit(handler)
	handler = h.withRateLimit(handler)
	handler = h.withCORS(handler)
	handler = h.withObserve(handler, routeResolver)
	handler = h.withRequestID(handler)
	return h, handler
}

func (h *Handler) authenticateRunner(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid runner token")
			return
		}
		if !h.disableRunnerLegacy && len(h.runnerToken) > 0 &&
			subtle.ConstantTimeCompare([]byte(token), h.runnerToken) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		if h.service != nil {
			_, valid, err := h.service.AuthenticateRunnerCredential(r.Context(), token, time.Now().UTC())
			if err == nil && valid {
				next.ServeHTTP(w, r)
				return
			}
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid runner token")
	})
}

func (h *Handler) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		actor, ok := h.resolveActor(r.Context(), token)
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		ctx := context.WithValue(r.Context(), actorContextKey{}, actor)
		ctx = context.WithValue(ctx, tokenContextKey{}, token)
		if info := requestLogInfoFromContext(ctx); info != nil {
			info.userID = actor.ID
		}
		if actor.MustChangePassword && !passwordChangeAllowedRoute(r) {
			writeServiceError(w, model.ErrPasswordChangeRequired)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func passwordChangeAllowedRoute(r *http.Request) bool {
	switch r.Method + " " + r.URL.Path {
	case "GET /api/v1/auth/me", "POST /api/v1/auth/password", "POST /api/v1/auth/logout":
		return true
	default:
		return false
	}
}

func (h *Handler) resolveActor(ctx context.Context, token string) (model.User, bool) {
	bootstrapConfigured := false
	if h.service != nil {
		matched, configured, err := h.service.AuthenticateBootstrapToken(ctx, token)
		if err != nil {
			return model.User{}, false
		}
		if matched && h.bootstrapUser.ID > 0 {
			return h.bootstrapUser, true
		}
		bootstrapConfigured = configured
	}
	if !bootstrapConfigured && len(h.bootstrapToken) > 0 &&
		subtle.ConstantTimeCompare([]byte(token), h.bootstrapToken) == 1 {
		return h.bootstrapUser, true
	}
	if h.service != nil {
		actor, ok, err := h.service.AuthenticateBearerToken(ctx, token)
		if err == nil && ok {
			return actor, true
		}
	}
	if h.tokenAuthenticator != nil {
		if actor, ok := h.tokenAuthenticator(token); ok && actor.ID > 0 {
			return actor, true
		}
	}
	return model.User{}, false
}

func requestActor(r *http.Request) model.User {
	actor, _ := r.Context().Value(actorContextKey{}).(model.User)
	return actor
}

func requestToken(r *http.Request) string {
	token, _ := r.Context().Value(tokenContextKey{}).(string)
	return token
}

func (h *Handler) healthz(w http.ResponseWriter, r *http.Request) {
	// Liveness only: process is reachable. Dependency state belongs to /readyz.
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"service": "parametron-pdm",
		"version": Version,
	})
}

type createProjectRequest struct {
	Slug              string          `json:"slug"`
	Name              string          `json:"name"`
	Visibility        string          `json:"visibility"`
	StorageQuotaBytes json.RawMessage `json:"storage_quota_bytes"`
	OwnerID           *int64          `json:"owner_id"`
}

type createRepositoryRequest struct {
	Slug       string `json:"slug"`
	Visibility string `json:"visibility"`
}

type projectsResponse struct {
	Projects []model.Project `json:"projects"`
}

type repositoriesResponse struct {
	Repositories []model.Repository `json:"repositories"`
}

type errorEnvelope struct {
	Error apiError `json:"error"`
}

type apiError struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func (h *Handler) createProject(w http.ResponseWriter, r *http.Request) {
	var req createProjectRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	input := service.CreateProjectInput{
		Slug:       req.Slug,
		Name:       req.Name,
		Visibility: req.Visibility,
		OwnerID:    req.OwnerID,
	}
	if len(req.StorageQuotaBytes) > 0 {
		input.StorageQuotaSet = true
		if strings.TrimSpace(string(req.StorageQuotaBytes)) != "null" {
			var parsed int64
			if err := json.Unmarshal(req.StorageQuotaBytes, &parsed); err != nil || parsed < 0 {
				if requestActor(r).IsInstanceAdmin {
					writeError(w, http.StatusBadRequest, "invalid_request", "storage_quota_bytes must be null or a non-negative integer")
					return
				}
			} else {
				input.StorageQuotaBytes = &parsed
			}
		}
	}
	project, err := h.service.CreateProject(r.Context(), requestActor(r), input, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/projects/"+project.Slug)
	writeJSON(w, http.StatusCreated, project)
}

func (h *Handler) listProjects(w http.ResponseWriter, r *http.Request) {
	includeArchived, _, err := parseOptionalBoolQuery(r, "include_archived")
	if err != nil {
		writeServiceError(w, err)
		return
	}
	projects, err := h.service.ListProjectsWithOptions(r.Context(), requestActor(r), includeArchived)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if projects == nil {
		projects = []model.Project{}
	}
	writeJSON(w, http.StatusOK, projectsResponse{Projects: projects})
}

func (h *Handler) getProject(w http.ResponseWriter, r *http.Request) {
	project, err := h.service.GetProject(r.Context(), requestActor(r), r.PathValue("project"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, project)
}

func (h *Handler) listTeamMembers(w http.ResponseWriter, r *http.Request) {
	result, err := h.service.ListTeamMembers(r.Context(), requestActor(r), r.PathValue("project"), r.PathValue("team"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) replaceTeamMembers(w http.ResponseWriter, r *http.Request) {
	var req service.ReplaceTeamMembersInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.ReplaceTeamMembers(r.Context(), requestActor(r), r.PathValue("project"), r.PathValue("team"), req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) listBranches(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	result, err := h.service.ListBranches(r.Context(), requestActor(r), repoID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if result.Branches == nil {
		result.Branches = []model.Branch{}
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getBranch(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	branch, err := h.service.GetBranch(r.Context(), requestActor(r), repoID, r.PathValue("name"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, branch)
}

func (h *Handler) createBranch(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req service.CreateBranchInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	branch, err := h.service.CreateBranch(r.Context(), requestActor(r), repoID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/repos/"+strconv.FormatInt(repoID, 10)+"/branches/"+branch.Name)
	writeJSON(w, http.StatusCreated, branch)
}

func (h *Handler) deleteBranch(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	result, err := h.service.DeleteBranch(r.Context(), requestActor(r), repoID, r.PathValue("name"), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type validatePolicyRequest struct {
	Files map[string]string `json:"files"`
}

func (h *Handler) validateProjectPolicy(w http.ResponseWriter, r *http.Request) {
	var req validatePolicyRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.ValidateProjectPolicy(r.Context(), requestActor(r), r.PathValue("project"), req.Files)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) createRepository(w http.ResponseWriter, r *http.Request) {
	var req createRepositoryRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	projectSlug := r.PathValue("project")
	repository, err := h.service.CreateRepository(r.Context(), requestActor(r), projectSlug, service.CreateRepositoryInput{
		Slug:       req.Slug,
		Visibility: req.Visibility,
	}, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/projects/"+projectSlug+"/repos/"+repository.Slug)
	writeJSON(w, http.StatusCreated, repository)
}

func (h *Handler) listRepositories(w http.ResponseWriter, r *http.Request) {
	includeArchived, _, err := parseOptionalBoolQuery(r, "include_archived")
	if err != nil {
		writeServiceError(w, err)
		return
	}
	repositories, err := h.service.ListRepositoriesWithOptions(r.Context(), requestActor(r), r.PathValue("project"), includeArchived)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if repositories == nil {
		repositories = []model.Repository{}
	}
	writeJSON(w, http.StatusOK, repositoriesResponse{Repositories: repositories})
}

func (h *Handler) getRepository(w http.ResponseWriter, r *http.Request) {
	repository, err := h.service.GetRepository(r.Context(), requestActor(r), r.PathValue("project"), r.PathValue("repo"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, repository)
}

func (h *Handler) putDependencyGraph(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req service.DependencyGraphInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	graph, err := h.service.IngestDependencyGraph(r.Context(), requestActor(r), repoID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, graph)
}

func (h *Handler) getDependencyGraph(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	graph, err := h.service.GetLatestDependencyGraph(r.Context(), requestActor(r), repoID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, graph)
}

func (h *Handler) checkoutAppend(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req service.CheckoutAppendInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.CheckoutAppend(r.Context(), requestActor(r), repoID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) listLocks(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	result, err := h.service.ListRepositoryLocks(r.Context(), requestActor(r), repoID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) heartbeatLocks(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req service.LockHeartbeatInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.HeartbeatLocks(r.Context(), requestActor(r), repoID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) transferLock(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	lockID, ok := jobIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req service.LockTransferInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.TransferLock(r.Context(), requestActor(r), repoID, lockID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) checkout(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req service.CheckoutInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.Checkout(r.Context(), requestActor(r), repoID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) checkin(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req service.CheckinInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.Checkin(r.Context(), requestActor(r), repoID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type createUploadTargetRequest struct {
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

func (h *Handler) createUploadTarget(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req createUploadTargetRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	target, err := h.service.CreateUploadTarget(r.Context(), requestActor(r), repoID, req.SHA256, req.SizeBytes)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, target)
}

func (h *Handler) releaseLockGroup(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	result, err := h.service.ReleaseLockGroup(r.Context(), requestActor(r), repoID, r.PathValue("group"), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type deadlineExtendingReader struct {
	reader     io.Reader
	controller *http.ResponseController
	idle       time.Duration
}

func (r *deadlineExtendingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		_ = r.controller.SetReadDeadline(time.Now().Add(r.idle))
	}
	return n, err
}

func (h *Handler) putObject(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	digest := r.PathValue("sha256")
	sizeRaw := query.Get("size")
	expires := query.Get("expires")
	signature := query.Get("signature")
	expectedSize, err := h.service.VerifyObjectPutPresign(digest, sizeRaw, expires, signature)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if r.ContentLength < 0 || (r.ContentLength == 0 && r.Header.Get("Content-Length") == "") {
		writeError(w, http.StatusLengthRequired, "length_required", "Content-Length header is required")
		return
	}
	if r.ContentLength != expectedSize {
		writeError(w, http.StatusBadRequest, "size_mismatch", "Content-Length does not match signed object size")
		return
	}
	idle := h.objectUploadIdleTimeout
	if idle <= 0 {
		idle = defaultObjectUploadIdleTimeout
	}
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(idle))
	body := &deadlineExtendingReader{
		reader:     r.Body,
		controller: controller,
		idle:       idle,
	}
	info, err := h.service.PutObject(r.Context(), digest, sizeRaw, expires, signature, body)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sha256":     info.SHA256,
		"size_bytes": info.SizeBytes,
	})
}

func (h *Handler) getObject(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	reader, info, err := h.service.OpenObject(
		r.Context(), r.PathValue("sha256"), query.Get("expires"), query.Get("signature"),
	)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	defer reader.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.SizeBytes, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, reader)
}

func repositoryIDFromRequest(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("repo"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func jobIDFromRequest(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func (h *Handler) createJob(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req service.CreateJobInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	job, err := h.service.CreateJob(r.Context(), requestActor(r), repoID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, job)
}

func (h *Handler) getJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := jobIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	job, err := h.service.GetJob(r.Context(), requestActor(r), jobID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

type registerRunnerResponse struct {
	model.Runner
	StorageOrigin *string `json:"storage_origin"`
}

func (h *Handler) registerRunner(w http.ResponseWriter, r *http.Request) {
	token, _ := bearerToken(r.Header.Get("Authorization"))
	var req service.RunnerRegistrationInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	runner, err := h.service.RegisterRunner(r.Context(), token, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, registerRunnerResponse{
		Runner:        runner,
		StorageOrigin: h.service.StorageOrigin(),
	})
}

type runnerHeartbeatRequest struct {
	RunnerID int64              `json:"runner_id"`
	Check    *model.RunnerCheck `json:"check,omitempty"`
}

type runnerHeartbeatResponse struct {
	model.Runner
	CheckRequested bool `json:"check_requested"`
}

func (h *Handler) heartbeatRunner(w http.ResponseWriter, r *http.Request) {
	token, _ := bearerToken(r.Header.Get("Authorization"))
	var req runnerHeartbeatRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.RunnerID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "runner_id is required")
		return
	}
	runner, err := h.service.HeartbeatRunnerWithCheck(r.Context(), req.RunnerID, token, req.Check)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runnerHeartbeatResponse{
		Runner:         runner,
		CheckRequested: runner.CheckRequested,
	})
}

func (h *Handler) pickTask(w http.ResponseWriter, r *http.Request) {
	token, _ := bearerToken(r.Header.Get("Authorization"))
	var req runnerHeartbeatRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.RunnerID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "runner_id is required")
		return
	}
	result, err := h.service.PickJob(r.Context(), req.RunnerID, token, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) createRunnerArtifactUploadTarget(w http.ResponseWriter, r *http.Request) {
	jobID, ok := jobIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	jobToken, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		writeServiceError(w, model.ErrInvalidJobToken)
		return
	}
	var req createUploadTargetRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	target, err := h.service.CreateRunnerArtifactUploadTarget(r.Context(), jobID, jobToken, req.SHA256, req.SizeBytes)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, target)
}

func (h *Handler) completeRunnerJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := jobIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	jobToken, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		writeServiceError(w, model.ErrInvalidJobToken)
		return
	}
	var req service.JobCompletionInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	job, err := h.service.CompleteRunnerJob(r.Context(), jobID, jobToken, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func bearerToken(header string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(header), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	token := strings.TrimSpace(parts[1])
	if token == "" {
		return "", false
	}
	return token, true
}

func requestMeta(r *http.Request) service.RequestMeta {
	ipAddress := r.RemoteAddr
	if host, _, err := net.SplitHostPort(ipAddress); err == nil {
		ipAddress = host
	}
	return service.RequestMeta{
		Origin:    audit.OriginAPI,
		IPAddress: ipAddress,
		UserAgent: r.UserAgent(),
	}
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return errors.New("request body must be a valid JSON object")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain a single JSON value")
	}
	return nil
}

func writeServiceError(w http.ResponseWriter, err error) {
	var domainErr *model.Error
	if errors.As(err, &domainErr) {
		if domainErr.Code == "too_many_sign_ins" {
			if details, ok := domainErr.Details["retry_after_seconds"]; ok {
				switch value := details.(type) {
				case int:
					w.Header().Set("Retry-After", strconv.Itoa(value))
				case int64:
					w.Header().Set("Retry-After", strconv.FormatInt(value, 10))
				case float64:
					w.Header().Set("Retry-After", strconv.Itoa(int(value)))
				}
			}
		}
		writeJSON(w, statusForCode(domainErr.Code), errorEnvelope{Error: apiError{
			Code:    domainErr.Code,
			Message: domainErr.Message,
			Details: domainErr.Details,
		}})
		return
	}
	writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
}

func statusForCode(code string) int {
	switch code {
	case "invalid_slug", "invalid_name", "invalid_visibility", "invalid_request", "visibility_exceeds_project",
		"unsupported_lock_scope", "invalid_path", "invalid_sha256", "invalid_change",
		"invalid_idempotency_key", "invalid_base_commit", "invalid_message", "digest_mismatch", "size_mismatch",
		"invalid_runner_name", "invalid_scope", "invalid_commit", "invalid_job_status", "invalid_artifact",
		"unsupported_workflow", "invalid_branch_name", "invalid_branch_start",
		"invalid_dependency_graph", "invalid_transfer_target",
		"invalid_issue_type", "invalid_work_item_fields", "invalid_relation", "invalid_comment",
		"invalid_pull_request", "invalid_review", "invalid_resolution", "invalid_repo_metadata",
		"self_review_not_allowed",
		"record_package_invalid", "config_repo_fork_prohibited", "not_a_fork", "sync_confirmation_required",
		"invalid_view", "invalid_view_filter", "invalid_webhook_endpoint", "invalid_events",
		"invalid_job_definition", "invalid_capabilities",
		"runner_identity_mismatch", "runner_scope_mismatch",
		"invalid_username", "invalid_email", "invalid_password", "invalid_settings",
		"invalid_team", "invalid_needed", "invalid_policy",
		"invalid_attachment_path", "invalid_attachment_type", "invalid_attachment_size",
		"password_unchanged",
		"confirmation_required":
		return http.StatusBadRequest
	case "forbidden", "invalid_presigned_url", "fork_visibility_exceeds_source", "cors_origin_not_allowed", "runner_revoked", "invalid_setup_code", "project_create_forbidden", "wrong_password", "password_change_required":
		return http.StatusForbidden
	case "request_too_large", "attachment_too_large", "file_too_large":
		return http.StatusRequestEntityTooLarge
	case "rate_limited", "setup_code_locked", "too_many_sign_ins":
		return http.StatusTooManyRequests
	case "invalid_job_token", "invalid_runner_token", "invalid_credentials", "invalid_join_key":
		return http.StatusUnauthorized
	case "join_key_expired":
		return http.StatusGone
	case "not_found", "object_not_found", "config_repo_not_found", "team_not_found", "user_not_found", "branch_not_found",
		"dependency_graph_not_found", "work_item_not_found", "relation_not_found",
		"record_not_found", "record_package_not_found", "fork_source_not_found", "sync_plan_not_found",
		"webhook_endpoint_not_found", "api_token_not_found", "runner_credential_not_found",
		"attachment_not_found", "commit_not_found", "file_not_found", "not_checked_out":
		return http.StatusNotFound
	case "project_exists", "repository_exists", "stale_base", "lock_conflict", "lock_not_held",
		"idempotency_conflict", "request_hash_mismatch", "path_exists", "path_not_found",
		"missing_object", "intent_prepared", "object_conflict", "invalid_job_state", "self_lockout",
		"branch_exists", "default_branch_protected", "branch_in_use",
		"relation_exists", "relation_cycle", "invalid_work_item_state", "conflict",
		"merge_conflict", "approval_required", "config_repo_pr_required", "default_branch_checkin_blocked", "changes_requested_blocked", "new_commit_required",
		"workflow_guard_failed", "workflow_transition_not_allowed", "workflow_action_failed",
		"record_package_conflict", "quota_exceeded", "sync_conflict", "sync_plan_stale",
		"sync_up_to_date", "sync_plan_not_pending", "sync_base_invalid", "webhook_endpoint_exists",
		"user_exists", "runner_exists", "runner_not_online", "join_key_used",
		"attachment_exists", "attachment_object_missing",
		"force_required", "config_repo_protected", "project_archived", "repository_archived", "repository_read_only", "merge_in_progress",
		"setup_already_done", "project_limit_reached", "repository_limit_reached", "user_disabled", "server_account",
		"settings_changed", "settings_busy",
		"email_not_set_up", "test_running",
		"task_running", "task_fixed", "no_backup_folder",
		"webhook_disabled",
		"repository_has_active_locks", "repository_has_active_jobs", "repository_has_open_pull_requests",
		"project_has_active_locks", "project_has_active_jobs", "project_has_open_pull_requests":
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorEnvelope{Error: apiError{Code: code, Message: message}})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
