package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/store"
)

const (
	runnerJoinKeyAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	runnerJoinKeyLength   = 20
	runnerJoinKeyTTL      = 1 * time.Hour
	dummyOriginDigest     = "0000000000000000000000000000000000000000000000000000000000000000"
)

// CreateRunnerJoinKeyInput is the admin request to create a runner waiting for
// a one-time join key.
type CreateRunnerJoinKeyInput struct {
	Name      string `json:"name"`
	ProjectID *int64 `json:"project_id"`
}

// RunnerJoinKeyIssue is the 201 response containing a one-time join key.
type RunnerJoinKeyIssue struct {
	Runner    model.Runner `json:"runner"`
	JoinKey   string       `json:"join_key"`
	ExpiresAt string       `json:"expires_at"`
}

// JoinRunnerInput is the unauthenticated runner join payload.
type JoinRunnerInput struct {
	JoinKey string `json:"join_key"`
	Token   string `json:"token"`
}

// JoinRunnerResult is the 200 response for POST /api/v1/runner/join.
type JoinRunnerResult struct {
	RunnerID int64  `json:"runner_id"`
	Name     string `json:"name"`
	Scope    string `json:"scope"`
}

func newRunnerJoinKey() (string, error) {
	const alphaLen = len(runnerJoinKeyAlphabet) // 31
	const maxValid = 256 - (256 % alphaLen)     // 248 (unbiased)
	chars := make([]byte, 0, runnerJoinKeyLength)
	buf := make([]byte, 32)
	for len(chars) < runnerJoinKeyLength {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("generate join key: %w", err)
		}
		for _, b := range buf {
			if int(b) >= maxValid {
				continue
			}
			chars = append(chars, runnerJoinKeyAlphabet[int(b)%alphaLen])
			if len(chars) == runnerJoinKeyLength {
				break
			}
		}
	}
	return fmt.Sprintf("join-%s-%s-%s-%s", chars[0:5], chars[5:10], chars[10:15], chars[15:20]), nil
}

func validateRunnerSelfToken(token string) error {
	if !strings.HasPrefix(token, runnerCredentialPrefix) {
		return model.NewError("invalid_request", "token must start with pdp_runner_")
	}
	secret := strings.TrimPrefix(token, runnerCredentialPrefix)
	if len(secret) == 0 {
		return model.NewError("invalid_request", "token must contain at least 32 random bytes")
	}
	allHex := true
	seen := make(map[byte]struct{}, len(secret))
	for i := 0; i < len(secret); i++ {
		c := secret[i]
		isLower := c >= 'a' && c <= 'z'
		isUpper := c >= 'A' && c <= 'Z'
		isDigit := c >= '0' && c <= '9'
		isHex := isDigit || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isLower && !isUpper && !isDigit && c != '-' && c != '_' {
			return model.NewError("invalid_request", "token contains invalid characters")
		}
		if !isHex {
			allHex = false
		}
		seen[c] = struct{}{}
	}
	if allHex {
		if len(secret) < 64 {
			return model.NewError("invalid_request", "token must contain at least 32 random bytes")
		}
	} else {
		decoded, err := base64.RawURLEncoding.DecodeString(secret)
		if err != nil {
			if len(secret) < 43 {
				return model.NewError("invalid_request", "token must contain at least 32 random bytes")
			}
		} else if len(decoded) < 32 {
			return model.NewError("invalid_request", "token must contain at least 32 random bytes")
		}
	}
	if len(seen) < 8 {
		return model.NewError("invalid_request", "token is too weak")
	}
	return nil
}

// runnerScopeString formats a runner's project scope for API responses.
func runnerScopeString(projectID *int64) string {
	if projectID == nil {
		return "global"
	}
	return fmt.Sprintf("project:%d", *projectID)
}

// StorageOrigin returns the scheme, host, and port derived from signed object
// URLs, or nil for local storage.
func (s *Service) StorageOrigin() *string {
	signer := s.urlSigner
	if signer == nil {
		signer = s.presigner
	}
	if signer == nil {
		return nil
	}
	if _, isLocal := signer.(*objstore.Presigner); isLocal {
		return nil
	}
	rawURL, _, err := signer.PresignedURL("GET", dummyOriginDigest, time.Now().UTC())
	if err != nil {
		return nil
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Hostname() == "" {
		return nil
	}
	scheme := strings.ToLower(parsed.Scheme)
	port := parsed.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return nil
		}
	}
	origin := fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(parsed.Hostname(), port))
	return &origin
}

// CreateRunnerJoinKey creates a new runner waiting to join with a one-time
// join key valid for 1 hour. Instance admin only.
func (s *Service) CreateRunnerJoinKey(ctx context.Context, actor model.User, input CreateRunnerJoinKeyInput, meta RequestMeta) (RunnerJoinKeyIssue, error) {
	if !actor.IsInstanceAdmin {
		return RunnerJoinKeyIssue{}, model.ErrForbidden
	}
	if err := model.ValidateRunnerName(input.Name); err != nil {
		return RunnerJoinKeyIssue{}, err
	}
	joinKey, err := newRunnerJoinKey()
	if err != nil {
		return RunnerJoinKeyIssue{}, model.NewError("storage_failed", "generate join key failed")
	}
	now := time.Now().UTC()
	expiresAt := now.Add(runnerJoinKeyTTL)
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	runner, err := s.store.CreateRunnerJoinKey(ctx, store.CreateRunnerJoinKeyParams{
		Name:        input.Name,
		ProjectID:   input.ProjectID,
		JoinKeyHash: hashSecret(joinKey),
		ExpiresAt:   expiresAt,
		ActorID:     actor.ID,
		Origin:      origin,
		IPAddress:   meta.IPAddress,
		Now:         now,
	})
	if err != nil {
		if model.Code(err) != "" {
			return RunnerJoinKeyIssue{}, err
		}
		return RunnerJoinKeyIssue{}, model.NewError("storage_failed", "create runner join key failed")
	}
	enriched, err := s.store.EnrichRunner(ctx, runner, now)
	if err != nil {
		return RunnerJoinKeyIssue{}, model.NewError("storage_failed", "enrich runner failed")
	}
	return RunnerJoinKeyIssue{
		Runner:    enriched,
		JoinKey:   joinKey,
		ExpiresAt: expiresAt.Format(time.RFC3339Nano),
	}, nil
}

// ReplaceRunnerJoinKey issues a fresh one-time join key for an existing
// non-revoked runner, revoking all active credentials and recovering any
// running job with the configured stale-job policy. Instance admin only.
func (s *Service) ReplaceRunnerJoinKey(ctx context.Context, actor model.User, runnerID int64, meta RequestMeta) (RunnerJoinKeyIssue, error) {
	if !actor.IsInstanceAdmin {
		return RunnerJoinKeyIssue{}, model.ErrForbidden
	}
	joinKey, err := newRunnerJoinKey()
	if err != nil {
		return RunnerJoinKeyIssue{}, model.NewError("storage_failed", "generate join key failed")
	}
	now := time.Now().UTC()
	expiresAt := now.Add(runnerJoinKeyTTL)
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	runner, err := s.store.ReplaceRunnerJoinKey(ctx, store.ReplaceRunnerJoinKeyParams{
		RunnerID:    runnerID,
		JoinKeyHash: hashSecret(joinKey),
		ExpiresAt:   expiresAt,
		ActorID:     actor.ID,
		Origin:      origin,
		IPAddress:   meta.IPAddress,
		Now:         now,
	})
	if err != nil {
		if model.Code(err) != "" {
			return RunnerJoinKeyIssue{}, err
		}
		return RunnerJoinKeyIssue{}, model.NewError("storage_failed", "replace runner join key failed")
	}
	_, _, policy := s.effectiveRunnerPolicies()
	if _, err := s.store.RecoverStaleJobs(ctx, store.RecoverStaleJobsParams{
		Now: now, LeaseDuration: s.effectiveJobLease(), Policy: policy,
	}); err != nil {
		return RunnerJoinKeyIssue{}, model.NewError("storage_failed", "recover runner jobs failed")
	}
	enriched, err := s.store.EnrichRunner(ctx, runner, now)
	if err != nil {
		return RunnerJoinKeyIssue{}, model.NewError("storage_failed", "enrich runner failed")
	}
	return RunnerJoinKeyIssue{
		Runner:    enriched,
		JoinKey:   joinKey,
		ExpiresAt: expiresAt.Format(time.RFC3339Nano),
	}, nil
}

// JoinRunner exchanges a one-time join key for the runner's self-generated
// credential token. Repeating the same key and token returns the same result
// until the key expires.
func (s *Service) JoinRunner(ctx context.Context, input JoinRunnerInput, meta RequestMeta) (JoinRunnerResult, error) {
	if err := validateRunnerSelfToken(input.Token); err != nil {
		return JoinRunnerResult{}, err
	}
	joinKey := strings.TrimSpace(input.JoinKey)
	if joinKey == "" {
		return JoinRunnerResult{}, model.ErrInvalidJoinKey
	}
	prefix := input.Token
	if len(prefix) > 16 {
		prefix = prefix[:16]
	}
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginRunner
	}
	runner, err := s.store.JoinRunner(ctx, store.JoinRunnerParams{
		JoinKeyHash: hashSecret(joinKey),
		TokenHash:   hashSecret(input.Token),
		TokenPrefix: prefix,
		Origin:      origin,
		IPAddress:   meta.IPAddress,
		Now:         time.Now().UTC(),
	})
	if err != nil {
		if model.Code(err) != "" {
			return JoinRunnerResult{}, err
		}
		return JoinRunnerResult{}, model.NewError("storage_failed", "join runner failed")
	}
	return JoinRunnerResult{
		RunnerID: runner.ID,
		Name:     runner.Name,
		Scope:    runnerScopeString(runner.ProjectID),
	}, nil
}

// RequestRunnerCheck marks a runner's self-check as pending and requests a new
// check report on the next heartbeat. Instance admin only.
func (s *Service) RequestRunnerCheck(ctx context.Context, actor model.User, runnerID int64, meta RequestMeta) (model.Runner, error) {
	if !actor.IsInstanceAdmin {
		return model.Runner{}, model.ErrForbidden
	}
	now := time.Now().UTC()
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	runner, err := s.store.RequestRunnerCheck(ctx, runnerID, actor.ID, origin, meta.IPAddress, now)
	if err != nil {
		if model.Code(err) != "" {
			return model.Runner{}, err
		}
		return model.Runner{}, model.NewError("storage_failed", "request runner check failed")
	}
	enriched, err := s.store.EnrichRunner(ctx, runner, now)
	if err != nil {
		return model.Runner{}, model.NewError("storage_failed", "enrich runner failed")
	}
	return enriched, nil
}
