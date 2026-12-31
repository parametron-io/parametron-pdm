package service

import (
	"context"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

const (
	defaultRunnerStaleAfter   = 90 * time.Second
	defaultRunnerOfflineAfter = 5 * time.Minute
	runnerCredentialPrefix    = "pdp_runner_"
)

// ConfigureRunnerLifecycle configures legacy runner-token compatibility,
// heartbeat stale/offline policies, job lease duration, and stale job policy.
func (s *Service) ConfigureRunnerLifecycle(legacyEnabled bool, staleAfter, offlineAfter, jobLease time.Duration, staleJobPolicy string) error {
	if staleAfter <= 0 {
		staleAfter = defaultRunnerStaleAfter
	}
	if offlineAfter <= 0 {
		offlineAfter = defaultRunnerOfflineAfter
	}
	if offlineAfter < staleAfter {
		return model.NewError("invalid_request", "runner offline-after must be >= runner stale-after")
	}
	if jobLease <= 0 {
		jobLease = JobTokenTTL
	}
	policy := strings.ToLower(strings.TrimSpace(staleJobPolicy))
	if policy == "" {
		policy = string(store.StaleJobPolicyRequeue)
	}
	if policy != string(store.StaleJobPolicyRequeue) && policy != string(store.StaleJobPolicyFail) {
		return model.NewError("invalid_request", "stale job policy must be requeue or fail")
	}
	s.runnerLegacyTokenEnabled = legacyEnabled
	s.runnerStaleAfter = staleAfter
	s.runnerOfflineAfter = offlineAfter
	s.jobLeaseDuration = jobLease
	s.staleJobPolicy = policy
	return nil
}

func (s *Service) effectiveJobLease() time.Duration {
	if s.jobLeaseDuration <= 0 {
		return JobTokenTTL
	}
	return s.jobLeaseDuration
}

func (s *Service) effectiveRunnerPolicies() (time.Duration, time.Duration, string) {
	staleAfter := s.runnerStaleAfter
	if staleAfter <= 0 {
		staleAfter = defaultRunnerStaleAfter
	}
	offlineAfter := s.runnerOfflineAfter
	if offlineAfter <= 0 {
		offlineAfter = defaultRunnerOfflineAfter
	}
	if offlineAfter < staleAfter {
		offlineAfter = staleAfter
	}
	policy := s.staleJobPolicy
	if policy == "" {
		policy = string(store.StaleJobPolicyRequeue)
	}
	return staleAfter, offlineAfter, policy
}

type runnerAuth struct {
	Runner       model.Runner
	CredentialID int64
	Legacy       bool
}

// resolveRunnerAuth validates a raw runner bearer token against active
// per-runner credentials or (when explicitly enabled) legacy runner token hash.
func (s *Service) resolveRunnerAuth(ctx context.Context, runnerID int64, rawToken string, now time.Time) (runnerAuth, error) {
	if strings.TrimSpace(rawToken) == "" {
		return runnerAuth{}, model.NewError("invalid_request", "runner token is required")
	}
	tokenHash := hashSecret(rawToken)
	runner, credential, err := s.store.ResolveRunnerCredential(ctx, tokenHash, now)
	if err == nil {
		if runner.ID != runnerID {
			return runnerAuth{}, model.ErrForbidden
		}
		return runnerAuth{Runner: runner, CredentialID: credential.ID}, nil
	}
	if model.Code(err) != "not_found" {
		return runnerAuth{}, model.NewError("storage_failed", "resolve runner credential failed")
	}
	var target model.Runner
	if runnerID > 0 {
		target, err = s.store.GetRunner(ctx, runnerID)
		if err != nil {
			return runnerAuth{}, err
		}
		if target.Status == model.RunnerStatusRevoked || target.RevokedAt != nil {
			return runnerAuth{}, model.ErrRunnerRevoked
		}
		if s.runnerLegacyTokenEnabled && target.TokenHash != "" && target.TokenHash == tokenHash {
			return runnerAuth{Runner: target, Legacy: true}, nil
		}
		return runnerAuth{}, model.ErrForbidden
	}
	return runnerAuth{}, model.ErrInvalidRunnerToken
}

// AuthenticateRunnerCredential resolves a per-runner credential raw token for
// HTTP middleware. It returns ok=false for unknown/revoked/expired tokens.
func (s *Service) AuthenticateRunnerCredential(ctx context.Context, rawToken string, now time.Time) (model.Runner, bool, error) {
	if strings.TrimSpace(rawToken) == "" {
		return model.Runner{}, false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	runner, _, err := s.store.ResolveRunnerCredential(ctx, hashSecret(rawToken), now)
	if err != nil {
		if model.Code(err) == "not_found" {
			return model.Runner{}, false, nil
		}
		return model.Runner{}, false, model.NewError("storage_failed", "resolve runner credential failed")
	}
	return runner, true, nil
}

func (s *Service) issueRunnerCredential(ctx context.Context, runnerID int64, label, auditAction string, revokeExisting bool, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (model.RunnerCredentialIssue, error) {
	token, err := newOpaqueToken()
	if err != nil {
		return model.RunnerCredentialIssue{}, model.NewError("storage_failed", "generate runner credential failed")
	}
	rawToken := runnerCredentialPrefix + token
	prefix := rawToken
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}
	credential, err := s.store.CreateRunnerCredential(ctx, store.CreateRunnerCredentialParams{
		RunnerID: runnerID, TokenHash: hashSecret(rawToken), Prefix: prefix, Label: label,
		RevokeExisting: revokeExisting, AuditAction: auditAction, ActorID: actorID,
		Origin: origin, IPAddress: ipAddress, Now: now,
	})
	if err != nil {
		if model.Code(err) != "" {
			return model.RunnerCredentialIssue{}, err
		}
		return model.RunnerCredentialIssue{}, model.NewError("storage_failed", "issue runner credential failed")
	}
	return model.RunnerCredentialIssue{
		RunnerID: runnerID, Credential: credential, Token: rawToken, TokenType: "Bearer",
	}, nil
}

// RunnerEnrollmentInput is an admin enrollment request creating a runner plus
// one per-runner credential (used for strict mode/migration).
type RunnerEnrollmentInput struct {
	Name          string   `json:"name"`
	OS            string   `json:"os"`
	EngineVersion string   `json:"engine_version"`
	Adapters      []string `json:"adapters"`
	Capabilities  []string `json:"capabilities,omitempty"`
	LicenseSlots  int      `json:"license_slots"`
	Scope         string   `json:"scope"`
	Label         string   `json:"label,omitempty"`
}

// EnrollRunner creates a pre-enrolled runner (offline) with a one-time
// per-runner credential. Requires instance admin.
func (s *Service) EnrollRunner(ctx context.Context, actor model.User, input RunnerEnrollmentInput, meta RequestMeta) (model.RunnerEnrollment, error) {
	if !actor.IsInstanceAdmin {
		return model.RunnerEnrollment{}, model.ErrForbidden
	}
	projectID, err := parseRunnerScope(input.Scope)
	if err != nil {
		return model.RunnerEnrollment{}, err
	}
	label := strings.TrimSpace(input.Label)
	if label == "" {
		label = "enrollment"
	}
	if len(label) > 128 || strings.ContainsAny(label, "\r\n\x00") {
		return model.RunnerEnrollment{}, model.NewError("invalid_request", "runner credential label is invalid")
	}
	capabilities, err := normalizeCapabilities(input.Capabilities)
	if err != nil {
		return model.RunnerEnrollment{}, err
	}
	if len(capabilities) == 0 {
		capabilities = []string{"engine"}
	}
	now := time.Now().UTC()
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	runner, err := s.store.CreateRunnerEnrollment(ctx, store.RegisterRunnerParams{
		Name: input.Name, ProjectID: projectID, OS: input.OS, EngineVersion: input.EngineVersion,
		Adapters: input.Adapters, Capabilities: capabilities, LicenseSlots: input.LicenseSlots,
		ActorID: actor.ID, Origin: origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		if model.Code(err) != "" {
			return model.RunnerEnrollment{}, err
		}
		return model.RunnerEnrollment{}, model.NewError("storage_failed", "create runner enrollment failed")
	}
	issue, err := s.issueRunnerCredential(ctx, runner.ID, label, "runner.credential_issued", false, actor.ID, origin, meta.IPAddress, now)
	if err != nil {
		return model.RunnerEnrollment{}, err
	}
	enriched, err := s.store.EnrichRunner(ctx, runner, now)
	if err != nil {
		return model.RunnerEnrollment{}, model.NewError("storage_failed", "enrich runner failed")
	}
	return model.RunnerEnrollment{
		Runner: enriched, Credential: issue.Credential, Token: issue.Token, TokenType: issue.TokenType,
	}, nil
}

// RotateRunnerCredential issues a fresh per-runner credential and revokes all
// previously active credentials for that runner. Instance admin only.
func (s *Service) RotateRunnerCredential(ctx context.Context, actor model.User, runnerID int64, label string, meta RequestMeta) (model.RunnerCredentialIssue, error) {
	if !actor.IsInstanceAdmin {
		return model.RunnerCredentialIssue{}, model.ErrForbidden
	}
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	return s.issueRunnerCredential(ctx, runnerID, strings.TrimSpace(label), "runner.credential_rotated", true, actor.ID, origin, meta.IPAddress, time.Now().UTC())
}

// RevokeRunnerCredentials revokes all active per-runner credentials.
func (s *Service) RevokeRunnerCredentials(ctx context.Context, actor model.User, runnerID int64, meta RequestMeta) (int, error) {
	if !actor.IsInstanceAdmin {
		return 0, model.ErrForbidden
	}
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	count, err := s.store.RevokeRunnerCredentials(ctx, runnerID, actor.ID, origin, meta.IPAddress, time.Now().UTC())
	if err != nil {
		if model.Code(err) != "" {
			return 0, err
		}
		return 0, model.NewError("storage_failed", "revoke runner credentials failed")
	}
	return count, nil
}

// RevokeRunner revokes a runner, its credentials, and recovers its running jobs
// under the configured stale-job policy.
func (s *Service) RevokeRunner(ctx context.Context, actor model.User, runnerID int64, meta RequestMeta) (model.Runner, error) {
	if !actor.IsInstanceAdmin {
		return model.Runner{}, model.ErrForbidden
	}
	now := time.Now().UTC()
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	runner, err := s.store.RevokeRunner(ctx, runnerID, actor.ID, origin, meta.IPAddress, now)
	if err != nil {
		if model.Code(err) != "" {
			return model.Runner{}, err
		}
		return model.Runner{}, model.NewError("storage_failed", "revoke runner failed")
	}
	_, _, policy := s.effectiveRunnerPolicies()
	if _, err := s.store.RecoverStaleJobs(ctx, store.RecoverStaleJobsParams{
		Now: now, LeaseDuration: s.effectiveJobLease(), Policy: policy,
	}); err != nil {
		return model.Runner{}, model.NewError("storage_failed", "recover revoked runner jobs failed")
	}
	enriched, err := s.store.EnrichRunner(ctx, runner, now)
	if err != nil {
		return model.Runner{}, model.NewError("storage_failed", "enrich runner failed")
	}
	return enriched, nil
}

// ListRunners lists bounded active (non-revoked) runners after deterministic
// state reconciliation.
func (s *Service) ListRunners(ctx context.Context, actor model.User, limit, offset int) ([]model.Runner, int, error) {
	if !actor.IsInstanceAdmin {
		return nil, 0, model.ErrForbidden
	}
	if limit < 0 || offset < 0 || limit > 200 {
		return nil, 0, model.NewError("invalid_request", "limit must be 0..200 and offset non-negative")
	}
	if limit == 0 {
		limit = 50
	}
	now := time.Now().UTC()
	staleAfter, offlineAfter, _ := s.effectiveRunnerPolicies()
	if _, err := s.store.ReconcileRunnerStates(ctx, store.ReconcileRunnerParams{
		Now: now, StaleAfter: staleAfter, OfflineAfter: offlineAfter,
	}); err != nil {
		return nil, 0, model.NewError("storage_failed", "reconcile runner states failed")
	}
	runners, total, err := s.store.ListRunners(ctx, limit, offset)
	if err != nil {
		return nil, 0, model.NewError("storage_failed", "list runners failed")
	}
	if err := s.store.EnrichRunners(ctx, runners, now); err != nil {
		return nil, 0, model.NewError("storage_failed", "enrich runners failed")
	}
	return runners, total, nil
}

// GetRunner returns one runner (including revoked runners) after deterministic
// state reconciliation.
func (s *Service) GetRunner(ctx context.Context, actor model.User, runnerID int64) (model.Runner, error) {
	if !actor.IsInstanceAdmin {
		return model.Runner{}, model.ErrForbidden
	}
	now := time.Now().UTC()
	staleAfter, offlineAfter, _ := s.effectiveRunnerPolicies()
	if _, err := s.store.ReconcileRunnerStates(ctx, store.ReconcileRunnerParams{
		Now: now, StaleAfter: staleAfter, OfflineAfter: offlineAfter,
	}); err != nil {
		return model.Runner{}, model.NewError("storage_failed", "reconcile runner states failed")
	}
	runner, err := s.store.GetRunner(ctx, runnerID)
	if err != nil {
		if model.Code(err) != "" {
			return model.Runner{}, err
		}
		return model.Runner{}, model.NewError("storage_failed", "load runner failed")
	}
	enriched, err := s.store.EnrichRunner(ctx, runner, now)
	if err != nil {
		return model.Runner{}, model.NewError("storage_failed", "enrich runner failed")
	}
	return enriched, nil
}

// ListRunnerCredentials lists credential metadata for a runner.
func (s *Service) ListRunnerCredentials(ctx context.Context, actor model.User, runnerID int64) ([]model.RunnerCredential, error) {
	if !actor.IsInstanceAdmin {
		return nil, model.ErrForbidden
	}
	if _, err := s.store.GetRunner(ctx, runnerID); err != nil {
		if model.Code(err) != "" {
			return nil, err
		}
		return nil, model.NewError("storage_failed", "load runner failed")
	}
	credentials, err := s.store.ListRunnerCredentials(ctx, runnerID)
	if err != nil {
		return nil, model.NewError("storage_failed", "list runner credentials failed")
	}
	return credentials, nil
}

// CancelJob cancels a queued/running job with repo:write authorization.
func (s *Service) CancelJob(ctx context.Context, actor model.User, jobID int64, reason string, meta RequestMeta) (model.Job, error) {
	job, err := s.store.GetJob(ctx, jobID)
	if err != nil {
		return model.Job{}, err
	}
	repo, err := s.store.GetRepositoryByID(ctx, job.RepoID)
	if err != nil {
		return model.Job{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, repo, PermissionRepoWrite); err != nil {
		return model.Job{}, err
	}
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	if _, err := s.store.CancelJob(ctx, store.CancelJobParams{
		JobID: jobID, ActorID: actor.ID, Reason: reason, Origin: origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	}); err != nil {
		if model.Code(err) != "" {
			return model.Job{}, err
		}
		return model.Job{}, model.NewError("storage_failed", "cancel job failed")
	}
	return s.getJob(ctx, jobID)
}

// RetryJob requeues a failed/canceled job with repo:write authorization.
func (s *Service) RetryJob(ctx context.Context, actor model.User, jobID int64, reason string, meta RequestMeta) (model.Job, error) {
	job, err := s.store.GetJob(ctx, jobID)
	if err != nil {
		return model.Job{}, err
	}
	repo, err := s.store.GetRepositoryByID(ctx, job.RepoID)
	if err != nil {
		return model.Job{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, repo, PermissionRepoWrite); err != nil {
		return model.Job{}, err
	}
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	if _, err := s.store.RetryJob(ctx, store.RetryJobParams{
		JobID: jobID, ActorID: actor.ID, Reason: reason, Origin: origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	}); err != nil {
		if model.Code(err) != "" {
			return model.Job{}, err
		}
		return model.Job{}, model.NewError("storage_failed", "retry job failed")
	}
	return s.getJob(ctx, jobID)
}
