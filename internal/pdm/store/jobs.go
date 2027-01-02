package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/recordpkg"
)

// RegisterRunnerParams carries runner registration metadata.
type RegisterRunnerParams struct {
	Name              string
	TokenHash         string
	ProjectID         *int64
	OS                string
	EngineVersion     string
	Adapters          []string
	Capabilities      []string
	LicenseSlots      int
	Protocol          *int
	Version           string
	CADVersion        string
	Check             *model.RunnerCheck
	KeepExistingToken bool
	ActorID           int64
	Origin            audit.Origin
	IPAddress         string
	Now               time.Time
}

// RegisterRunner upserts a runner by name and marks it online.
func (s *Store) RegisterRunner(ctx context.Context, params RegisterRunnerParams) (model.Runner, error) {
	if err := model.ValidateRunnerName(params.Name); err != nil {
		return model.Runner{}, err
	}
	if !params.KeepExistingToken && strings.TrimSpace(params.TokenHash) == "" {
		return model.Runner{}, model.NewError("invalid_request", "runner token hash is required")
	}
	if strings.TrimSpace(params.OS) == "" {
		return model.Runner{}, model.NewError("invalid_request", "runner os is required")
	}
	if strings.TrimSpace(params.EngineVersion) == "" {
		return model.Runner{}, model.NewError("invalid_request", "runner engine_version is required")
	}
	if params.LicenseSlots < 1 {
		return model.Runner{}, model.NewError("invalid_request", "license_slots must be at least 1")
	}
	if err := model.ValidateRunnerCheck(params.Check); err != nil {
		return model.Runner{}, err
	}
	adapters := normalizeAdapterList(params.Adapters)
	adaptersJSON, err := json.Marshal(adapters)
	if err != nil {
		return model.Runner{}, err
	}
	capabilities := normalizeAdapterList(params.Capabilities)
	if len(capabilities) == 0 {
		capabilities = []string{"engine"}
	}
	capabilitiesJSON, err := json.Marshal(capabilities)
	if err != nil {
		return model.Runner{}, err
	}
	licenseSlotsJSON, err := json.Marshal(map[string]int{"limit": params.LicenseSlots})
	if err != nil {
		return model.Runner{}, err
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	nowText := formatTimestamp(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Runner{}, fmt.Errorf("begin runner registration transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if params.ProjectID != nil {
		exists, err := slugExists(ctx, tx, `SELECT 1 FROM projects WHERE id = ?`, *params.ProjectID)
		if err != nil {
			return model.Runner{}, fmt.Errorf("check runner project scope: %w", err)
		}
		if !exists {
			return model.Runner{}, model.ErrNotFound
		}
	}

	var projectArg any
	if params.ProjectID != nil {
		projectArg = *params.ProjectID
	}

	var runnerID int64
	var existingState string
	var existingRevoked sql.NullString
	var existingJoinExpires sql.NullString
	auditAction := "runner.registered"
	err = tx.QueryRowContext(ctx, `SELECT id, state, revoked_at, join_expires_at FROM runners WHERE name = ? AND state != 'revoked'`, params.Name).Scan(&runnerID, &existingState, &existingRevoked, &existingJoinExpires)
	switch {
	case err == nil:
		auditAction = "runner.updated"
		if existingState == model.RunnerStatusRevoked || existingRevoked.Valid {
			return model.Runner{}, model.ErrRunnerRevoked
		}
		if !params.KeepExistingToken && existingJoinExpires.Valid && strings.TrimSpace(existingJoinExpires.String) != "" {
			return model.Runner{}, model.ErrRunnerExists
		}
		if params.KeepExistingToken {
			if _, err := tx.ExecContext(ctx,
				`UPDATE runners SET project_id = ?, os = ?, engine_version = ?,
				        adapters_json = ?, capabilities_json = ?, license_slots_json = ?,
				        status = 'online', state = 'online', last_heartbeat_at = ?,
				        state_changed_at = CASE WHEN state != 'online' THEN ? ELSE state_changed_at END
				 WHERE id = ?`,
				projectArg, params.OS, params.EngineVersion,
				string(adaptersJSON), string(capabilitiesJSON), string(licenseSlotsJSON), nowText, nowText, runnerID,
			); err != nil {
				return model.Runner{}, fmt.Errorf("update runner: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				`UPDATE runners SET project_id = ?, token_hash = ?, os = ?, engine_version = ?,
				        adapters_json = ?, capabilities_json = ?, license_slots_json = ?,
				        status = 'online', state = 'online', last_heartbeat_at = ?,
				        state_changed_at = CASE WHEN state != 'online' THEN ? ELSE state_changed_at END
				 WHERE id = ?`,
				projectArg, params.TokenHash, params.OS, params.EngineVersion,
				string(adaptersJSON), string(capabilitiesJSON), string(licenseSlotsJSON), nowText, nowText, runnerID,
			); err != nil {
				return model.Runner{}, fmt.Errorf("update runner: %w", err)
			}
		}
	case errors.Is(err, sql.ErrNoRows):
		if !params.KeepExistingToken {
			var revokedExists int
			revErr := tx.QueryRowContext(ctx, `SELECT 1 FROM runners WHERE name = ? AND state = 'revoked' LIMIT 1`, params.Name).Scan(&revokedExists)
			if revErr == nil {
				return model.Runner{}, model.ErrRunnerRevoked
			}
			if !errors.Is(revErr, sql.ErrNoRows) {
				return model.Runner{}, fmt.Errorf("check revoked runner by name: %w", revErr)
			}
		}
		result, err := tx.ExecContext(ctx,
			`INSERT INTO runners (project_id, name, token_hash, os, engine_version, adapters_json, capabilities_json, license_slots_json,
			                     status, state, last_heartbeat_at, state_changed_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'online', 'online', ?, ?, ?)`,
			projectArg, params.Name, params.TokenHash, params.OS, params.EngineVersion,
			string(adaptersJSON), string(capabilitiesJSON), string(licenseSlotsJSON), nowText, nowText, nowText,
		)
		if err != nil {
			return model.Runner{}, fmt.Errorf("insert runner: %w", err)
		}
		runnerID, err = result.LastInsertId()
		if err != nil {
			return model.Runner{}, fmt.Errorf("resolve runner id: %w", err)
		}
	default:
		return model.Runner{}, fmt.Errorf("load runner by name: %w", err)
	}
	if err := updateRunnerOptionalMetadataTx(ctx, tx, runnerID, params.Protocol, params.Version, params.CADVersion, params.Check); err != nil {
		return model.Runner{}, err
	}
	if existingState != "" && existingState != model.RunnerStatusOnline {
		if err := audit.Record(ctx, tx, audit.Event{
			Action: "runner.online", ActorCredential: fmt.Sprintf("runner:%d", runnerID),
			ScopeType: audit.ScopeSystem, Origin: normalizeOrigin(params.Origin), IPAddress: params.IPAddress,
			Metadata: map[string]any{
				"runnerId": runnerID, "name": params.Name,
				"previousState": existingState, "state": model.RunnerStatusOnline,
			},
			CreatedAt: now,
		}); err != nil {
			return model.Runner{}, err
		}
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    auditAction,
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"runnerId": runnerID, "name": params.Name, "engineVersion": params.EngineVersion,
			"adapters": adapters, "capabilities": capabilities, "licenseSlots": params.LicenseSlots,
		},
		CreatedAt: now,
	}); err != nil {
		return model.Runner{}, err
	}
	runner, err := getRunner(ctx, tx, runnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Runner{}, fmt.Errorf("commit runner registration: %w", err)
	}
	return runner, nil
}

// HeartbeatRunner validates the legacy runner token hash and updates the heartbeat.
func (s *Store) HeartbeatRunner(ctx context.Context, runnerID int64, tokenHash string, now time.Time) (model.Runner, error) {
	return s.HeartbeatRunnerWithCheck(ctx, runnerID, tokenHash, nil, now)
}

// HeartbeatRunnerWithCheck validates the legacy runner token hash, updates the
// heartbeat, and optionally persists a self-check result.
func (s *Store) HeartbeatRunnerWithCheck(ctx context.Context, runnerID int64, tokenHash string, check *model.RunnerCheck, now time.Time) (model.Runner, error) {
	if err := model.ValidateRunnerCheck(check); err != nil {
		return model.Runner{}, err
	}
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Runner{}, fmt.Errorf("begin heartbeat transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	runner, err := getRunnerTx(ctx, tx, runnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if runner.Status == model.RunnerStatusRevoked {
		return model.Runner{}, model.ErrRunnerRevoked
	}
	if runner.TokenHash != tokenHash {
		return model.Runner{}, model.ErrForbidden
	}
	if err := recordRunnerHeartbeatTx(ctx, tx, runner, now, audit.OriginRunner, "", "runner:"+fmt.Sprint(runnerID)); err != nil {
		return model.Runner{}, err
	}
	if check != nil {
		if err := updateRunnerCheckTx(ctx, tx, runnerID, check); err != nil {
			return model.Runner{}, err
		}
	}
	updated, err := getRunnerTx(ctx, tx, runnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Runner{}, fmt.Errorf("commit runner heartbeat: %w", err)
	}
	return updated, nil
}

// GetRunner loads one runner by id.
func (s *Store) GetRunner(ctx context.Context, runnerID int64) (model.Runner, error) {
	return getRunner(ctx, s.db, runnerID)
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

const runnerColumns = `id, project_id, name, token_hash, os, engine_version, adapters_json, capabilities_json, license_slots_json,
	status, state, revoked_at, state_changed_at, last_heartbeat_at, created_at,
	join_key_hash, join_token_hash, join_expires_at, joined_at,
	protocol, version, cad_version, check_status, check_code, check_detail, check_requested`

func getRunner(ctx context.Context, db rowQueryer, runnerID int64) (model.Runner, error) {
	row := db.QueryRowContext(ctx, `SELECT `+runnerColumns+` FROM runners WHERE id = ?`, runnerID)
	return scanRunner(row)
}

func getRunnerTx(ctx context.Context, tx *sql.Tx, runnerID int64) (model.Runner, error) {
	return getRunner(ctx, tx, runnerID)
}

func scanRunner(row scanner) (model.Runner, error) {
	var runner model.Runner
	var projectID, protocol sql.NullInt64
	var adaptersJSON, capabilitiesJSON, licenseSlotsJSON string
	var lastHeartbeat, revokedAt, stateChangedAt sql.NullString
	var joinExpiresAt, joinedAt sql.NullString
	var checkStatus, checkCode, checkDetail string
	var checkRequested int
	var legacyStatus, state string
	err := row.Scan(
		&runner.ID, &projectID, &runner.Name, &runner.TokenHash, &runner.OS, &runner.EngineVersion,
		&adaptersJSON, &capabilitiesJSON, &licenseSlotsJSON, &legacyStatus, &state,
		&revokedAt, &stateChangedAt, &lastHeartbeat, &runner.CreatedAt,
		&runner.JoinKeyHash, &runner.JoinTokenHash, &joinExpiresAt, &joinedAt,
		&protocol, &runner.Version, &runner.CADVersion, &checkStatus, &checkCode, &checkDetail, &checkRequested,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Runner{}, model.ErrNotFound
		}
		return model.Runner{}, fmt.Errorf("load runner: %w", err)
	}
	if projectID.Valid {
		value := projectID.Int64
		runner.ProjectID = &value
	}
	if err := json.Unmarshal([]byte(adaptersJSON), &runner.Adapters); err != nil {
		return model.Runner{}, fmt.Errorf("decode runner adapters: %w", err)
	}
	if err := json.Unmarshal([]byte(capabilitiesJSON), &runner.Capabilities); err != nil {
		return model.Runner{}, fmt.Errorf("decode runner capabilities: %w", err)
	}
	if runner.Capabilities == nil {
		runner.Capabilities = []string{}
	}
	var license struct {
		Limit int `json:"limit"`
	}
	if err := json.Unmarshal([]byte(licenseSlotsJSON), &license); err != nil {
		return model.Runner{}, fmt.Errorf("decode runner license slots: %w", err)
	}
	runner.LicenseSlots = license.Limit
	runner.Status = state
	if runner.Status == "" {
		runner.Status = legacyStatus
	}
	if revokedAt.Valid {
		value := revokedAt.String
		runner.RevokedAt = &value
	}
	if stateChangedAt.Valid {
		runner.StateChangedAt = stateChangedAt.String
	}
	if lastHeartbeat.Valid {
		runner.LastHeartbeatAt = lastHeartbeat.String
	}
	if joinExpiresAt.Valid {
		value := joinExpiresAt.String
		runner.JoinExpiresAt = &value
	}
	if joinedAt.Valid {
		value := joinedAt.String
		runner.JoinedAt = &value
	}
	if protocol.Valid {
		value := int(protocol.Int64)
		runner.Protocol = &value
	}
	if checkStatus != "" {
		runner.Check = &model.RunnerCheck{
			Status: checkStatus,
			Code:   checkCode,
			Detail: checkDetail,
		}
	}
	runner.CheckRequested = checkRequested != 0
	return runner, nil
}

// CreateJobParams carries the inputs for enqueuing a job.
type CreateJobParams struct {
	RepoID                int64
	CommitSHA             string
	Branch                string
	WorkItemID            *int64
	TriggerEvent          string
	WorkflowName          string
	Executor              string
	RequiredEngineVersion string
	RequiredAdapters      []string
	RequiredCapabilities  []string
	JobDefinition         *model.JobDefinition
	ActorID               int64
	Origin                audit.Origin
	IPAddress             string
	Now                   time.Time
}

// CreateJob inserts a queued job and its job.queued audit event in one
// transaction.
func (s *Store) CreateJob(ctx context.Context, params CreateJobParams) (model.Job, error) {
	if params.RepoID <= 0 || strings.TrimSpace(params.CommitSHA) == "" {
		return model.Job{}, model.NewError("invalid_request", "repository id and commit sha are required")
	}
	if strings.TrimSpace(params.TriggerEvent) == "" || strings.TrimSpace(params.WorkflowName) == "" {
		return model.Job{}, model.NewError("invalid_request", "trigger event and workflow name are required")
	}
	requiredAdapters := normalizeAdapterList(params.RequiredAdapters)
	adaptersJSON, err := json.Marshal(requiredAdapters)
	if err != nil {
		return model.Job{}, err
	}
	executor := strings.TrimSpace(params.Executor)
	if executor == "" {
		executor = "engine"
	}
	if executor != "engine" && executor != "shell" && executor != "container" {
		return model.Job{}, model.ErrInvalidJobDefinition
	}
	requiredCapabilities := normalizeAdapterList(params.RequiredCapabilities)
	if len(requiredCapabilities) == 0 {
		requiredCapabilities = []string{executor}
	}
	capabilitiesJSON, err := json.Marshal(requiredCapabilities)
	if err != nil {
		return model.Job{}, err
	}
	definition := params.JobDefinition
	if definition == nil {
		definition = &model.JobDefinition{Executor: executor}
	}
	if definition.Executor == "" {
		definition.Executor = executor
	}
	definitionJSON, err := json.Marshal(definition)
	if err != nil {
		return model.Job{}, err
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	createdAt := formatTimestamp(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Job{}, fmt.Errorf("begin job transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var workItemArg any
	if params.WorkItemID != nil {
		workItemArg = *params.WorkItemID
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO jobs (repo_id, commit_sha, work_item_id, trigger_event, workflow_name, executor,
		        required_engine_version, required_adapters_json, job_definition_json, required_capabilities_json, status, created_at, queued_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?)`,
		params.RepoID, params.CommitSHA, workItemArg, params.TriggerEvent, params.WorkflowName, executor,
		params.RequiredEngineVersion, string(adaptersJSON), string(definitionJSON), string(capabilitiesJSON), createdAt, createdAt,
	)
	if err != nil {
		return model.Job{}, fmt.Errorf("insert job: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.Job{}, fmt.Errorf("resolve job id: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "job.queued",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(params.RepoID),
		Origin:    params.Origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"jobId":                id,
			"commitSha":            params.CommitSHA,
			"branch":               params.Branch,
			"workflowName":         params.WorkflowName,
			"executor":             executor,
			"jobDefinition":        definition.Name,
			"requiredCapabilities": requiredCapabilities,
			"triggerEvent":         params.TriggerEvent,
		},
		CreatedAt: now,
	}); err != nil {
		return model.Job{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Job{}, fmt.Errorf("commit job creation: %w", err)
	}

	return model.Job{
		ID:                    id,
		RepoID:                params.RepoID,
		CommitSHA:             params.CommitSHA,
		WorkItemID:            params.WorkItemID,
		TriggerEvent:          params.TriggerEvent,
		WorkflowName:          params.WorkflowName,
		Executor:              executor,
		RequiredEngineVersion: params.RequiredEngineVersion,
		RequiredAdapters:      requiredAdapters,
		RequiredCapabilities:  requiredCapabilities,
		JobDefinition:         definition,
		Status:                model.JobQueued,
		CreatedAt:             createdAt,
	}, nil
}

// GetJob loads one job by id.
func (s *Store) GetJob(ctx context.Context, jobID int64) (model.Job, error) {
	return getJob(ctx, s.db, jobID)
}

func getJob(ctx context.Context, db rowQueryer, jobID int64) (model.Job, error) {
	row := db.QueryRowContext(ctx,
		`SELECT id, repo_id, commit_sha, work_item_id, trigger_event, workflow_name, executor,
		        required_engine_version, required_adapters_json, job_definition_json, required_capabilities_json, status, runner_id,
		        normalized_record_json, failure_json, exit_code, created_at, started_at, finished_at, attempt_count
		 FROM jobs WHERE id = ?`, jobID,
	)
	return scanJob(row)
}

func scanJob(row scanner) (model.Job, error) {
	var job model.Job
	var workItemID, runnerID, exitCode sql.NullInt64
	var requiredAdaptersJSON, jobDefinitionJSON, requiredCapabilitiesJSON string
	var normalizedRecord, failureJSON, startedAt, finishedAt sql.NullString
	var status string
	err := row.Scan(
		&job.ID, &job.RepoID, &job.CommitSHA, &workItemID, &job.TriggerEvent, &job.WorkflowName, &job.Executor,
		&job.RequiredEngineVersion, &requiredAdaptersJSON, &jobDefinitionJSON, &requiredCapabilitiesJSON, &status, &runnerID,
		&normalizedRecord, &failureJSON, &exitCode, &job.CreatedAt, &startedAt, &finishedAt, &job.AttemptCount,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Job{}, model.ErrNotFound
		}
		return model.Job{}, fmt.Errorf("load job: %w", err)
	}
	if workItemID.Valid {
		value := workItemID.Int64
		job.WorkItemID = &value
	}
	if runnerID.Valid {
		value := runnerID.Int64
		job.RunnerID = &value
	}
	if err := json.Unmarshal([]byte(requiredAdaptersJSON), &job.RequiredAdapters); err != nil {
		return model.Job{}, fmt.Errorf("decode job required adapters: %w", err)
	}
	if err := json.Unmarshal([]byte(requiredCapabilitiesJSON), &job.RequiredCapabilities); err != nil {
		return model.Job{}, fmt.Errorf("decode job required capabilities: %w", err)
	}
	if job.Executor == "" {
		job.Executor = "engine"
	}
	var definition model.JobDefinition
	if err := json.Unmarshal([]byte(jobDefinitionJSON), &definition); err != nil {
		return model.Job{}, fmt.Errorf("decode job definition: %w", err)
	}
	if definition.Executor == "" {
		definition.Executor = job.Executor
	}
	job.JobDefinition = &definition
	job.Status = model.JobStatus(status)
	if normalizedRecord.Valid {
		job.NormalizedRecord = json.RawMessage(normalizedRecord.String)
	}
	if failureJSON.Valid {
		var failure model.JobFailure
		if err := json.Unmarshal([]byte(failureJSON.String), &failure); err != nil {
			return model.Job{}, fmt.Errorf("decode job failure: %w", err)
		}
		job.Failure = &failure
	}
	if exitCode.Valid {
		value := int(exitCode.Int64)
		job.ExitCode = &value
	}
	if startedAt.Valid {
		value := startedAt.String
		job.StartedAt = &value
	}
	if finishedAt.Valid {
		value := finishedAt.String
		job.FinishedAt = &value
	}
	return job, nil
}

// ListQueuedJobs returns queued jobs in deterministic creation order.
func (s *Store) ListQueuedJobs(ctx context.Context) ([]model.Job, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, repo_id, commit_sha, work_item_id, trigger_event, workflow_name, executor,
		        required_engine_version, required_adapters_json, job_definition_json, required_capabilities_json, status, runner_id,
		        normalized_record_json, failure_json, exit_code, created_at, started_at, finished_at, attempt_count
		 FROM jobs WHERE status = 'queued' ORDER BY created_at ASC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list queued jobs: %w", err)
	}
	defer rows.Close()
	jobs := make([]model.Job, 0)
	for rows.Next() {
		job, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan queued job: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate queued jobs: %w", err)
	}
	return jobs, nil
}

// CountRunningJobsByRunner counts active assigned jobs for license-slot checks.
func (s *Store) CountRunningJobsByRunner(ctx context.Context, runnerID int64) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM jobs WHERE runner_id = ? AND status = 'running'`, runnerID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count running jobs: %w", err)
	}
	return count, nil
}

// AssignJobParams carries the pickle assignment inputs.
type AssignJobParams struct {
	JobID          int64
	RunnerID       int64
	JobTokenHash   string
	TokenExpiresAt time.Time
	Origin         audit.Origin
	IPAddress      string
	Now            time.Time
}

// AssignJobToRunner atomically transitions a queued job to running, stores the
// job-scoped token row, and records the job.picked audit event.
func (s *Store) AssignJobToRunner(ctx context.Context, params AssignJobParams) (model.Job, error) {
	if params.JobID <= 0 || params.RunnerID <= 0 || strings.TrimSpace(params.JobTokenHash) == "" {
		return model.Job{}, model.NewError("invalid_request", "job id, runner id, and job token are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	startedAt := formatTimestamp(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Job{}, fmt.Errorf("begin job assignment transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	job, err := getJob(ctx, tx, params.JobID)
	if err != nil {
		return model.Job{}, err
	}
	if job.Status != model.JobQueued {
		return model.Job{}, model.ErrInvalidJobState
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status = 'running', runner_id = ?, started_at = ? WHERE id = ? AND status = 'queued'`,
		params.RunnerID, startedAt, params.JobID,
	)
	if err != nil {
		return model.Job{}, fmt.Errorf("assign job: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return model.Job{}, fmt.Errorf("resolve assigned jobs: %w", err)
	}
	if affected != 1 {
		return model.Job{}, model.ErrInvalidJobState
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO job_tokens (token_hash, job_id, runner_id, expires_at, created_at) VALUES (?, ?, ?, ?, ?)`,
		params.JobTokenHash, params.JobID, params.RunnerID, formatTimestamp(params.TokenExpiresAt), startedAt,
	); err != nil {
		return model.Job{}, fmt.Errorf("insert job token: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:          "job.picked",
		ActorCredential: fmt.Sprintf("runner:%d", params.RunnerID),
		ScopeType:       audit.ScopeRepo,
		ScopeID:         audit.Ptr(job.RepoID),
		Origin:          params.Origin,
		IPAddress:       params.IPAddress,
		Metadata: map[string]any{
			"jobId":        job.ID,
			"runnerId":     params.RunnerID,
			"commitSha":    job.CommitSHA,
			"workflowName": job.WorkflowName,
			"executor":     job.Executor,
		},
		CreatedAt: now,
	}); err != nil {
		return model.Job{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Job{}, fmt.Errorf("commit job assignment: %w", err)
	}

	runnerID := params.RunnerID
	job.Status = model.JobRunning
	job.RunnerID = &runnerID
	job.StartedAt = &startedAt
	return job, nil
}

// ResolveJobToken validates a job-scoped token for jobID and returns the
// assigned runner id and job.
func (s *Store) ResolveJobToken(ctx context.Context, jobID int64, tokenHash string, now time.Time) (int64, model.Job, error) {
	if now.IsZero() {
		now = timeNow()
	}
	var tokenJobID, runnerID int64
	var expiresAt string
	err := s.db.QueryRowContext(ctx,
		`SELECT job_id, runner_id, expires_at FROM job_tokens WHERE token_hash = ?`, tokenHash,
	).Scan(&tokenJobID, &runnerID, &expiresAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, model.Job{}, model.ErrInvalidJobToken
		}
		return 0, model.Job{}, fmt.Errorf("load job token: %w", err)
	}
	if tokenJobID != jobID {
		return 0, model.Job{}, model.ErrInvalidJobToken
	}
	expires, err := time.Parse(time.RFC3339Nano, expiresAt)
	if err != nil || !expires.After(now) {
		return 0, model.Job{}, model.ErrInvalidJobToken
	}
	job, err := s.GetJob(ctx, jobID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return 0, model.Job{}, model.ErrInvalidJobToken
		}
		return 0, model.Job{}, err
	}
	return runnerID, job, nil
}

// CompleteJobArtifact describes one artifact row to store at completion.
type CompleteJobArtifact struct {
	Name        string
	ContentType string
	SizeBytes   int64
	SHA256      string
	StorageKey  string
}

// CompleteJobParams carries the inputs for completing a running job.
type CompleteJobParams struct {
	JobID            int64
	RunnerID         int64
	Status           model.JobStatus
	ExitCode         *int
	Failure          *model.JobFailure
	NormalizedRecord json.RawMessage
	Artifacts        []CompleteJobArtifact
	RecordPackage    *recordpkg.Package
	Origin           audit.Origin
	IPAddress        string
	Now              time.Time
}

// CompleteJob transitions a running job to a terminal status, stores artifacts
// and normalized output, invalidates job tokens, and records job.completed.
func (s *Store) CompleteJob(ctx context.Context, params CompleteJobParams) error {
	if params.JobID <= 0 || params.RunnerID <= 0 {
		return model.NewError("invalid_request", "job id and runner id are required")
	}
	switch params.Status {
	case model.JobPassed, model.JobFailed, model.JobCanceled:
	default:
		return model.NewError("invalid_job_status", "completion status must be passed, failed, or canceled")
	}
	if params.Status == model.JobPassed && params.Failure != nil {
		return model.NewError("invalid_request", "passed jobs must not carry failure details")
	}
	if len(params.NormalizedRecord) > 0 && !json.Valid(params.NormalizedRecord) {
		return model.NewError("invalid_request", "normalized_record must be valid JSON")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	finishedAt := formatTimestamp(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin job completion transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	job, err := getJob(ctx, tx, params.JobID)
	if err != nil {
		return err
	}
	if job.Status != model.JobRunning {
		return model.ErrInvalidJobState
	}
	if job.RunnerID == nil || *job.RunnerID != params.RunnerID {
		return model.ErrForbidden
	}

	quotaObjects := quotaObjectsForCompletion(params)
	projectID, quotaInfo, quotaErr := s.quotaTxCheck(ctx, tx, job.RepoID, quotaObjects, "job_completion", 0, fmt.Sprintf("runner:%d", params.RunnerID), params.Origin, params.IPAddress, now)
	if quotaErr != nil {
		return quotaErr
	}
	if quotaInfo != nil {
		_ = tx.Rollback()
		s.recordQuotaRejection(ctx, *quotaInfo, 0, fmt.Sprintf("runner:%d", params.RunnerID), params.Origin, params.IPAddress, now)
		return quotaInfo.err()
	}

	seenNames := make(map[string]struct{}, len(params.Artifacts))
	for _, artifact := range params.Artifacts {
		if strings.TrimSpace(artifact.Name) == "" || strings.TrimSpace(artifact.ContentType) == "" {
			return model.NewError("invalid_artifact", "artifact name and content_type are required")
		}
		if _, ok := seenNames[artifact.Name]; ok {
			return model.NewError("invalid_artifact", "duplicate artifact name")
		}
		seenNames[artifact.Name] = struct{}{}
		if err := model.ValidateSHA256(artifact.SHA256); err != nil {
			return err
		}
		if artifact.SizeBytes < 0 {
			return model.NewError("invalid_artifact", "artifact size_bytes must not be negative")
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO artifacts (job_id, repo_id, commit_sha, name, content_type, size_bytes, storage_key, sha256, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			params.JobID, job.RepoID, job.CommitSHA, artifact.Name, artifact.ContentType,
			artifact.SizeBytes, artifact.StorageKey, artifact.SHA256, finishedAt,
		); err != nil {
			if isUniqueConstraint(err) {
				return model.NewError("invalid_artifact", "duplicate artifact name")
			}
			return fmt.Errorf("insert artifact: %w", err)
		}
	}

	var normalizedArg any
	if len(params.NormalizedRecord) > 0 {
		normalizedArg = string(params.NormalizedRecord)
	}
	var failureArg any
	if params.Failure != nil {
		encoded, err := json.Marshal(params.Failure)
		if err != nil {
			return fmt.Errorf("encode job failure: %w", err)
		}
		failureArg = string(encoded)
	}
	var exitCodeArg any
	if params.ExitCode != nil {
		exitCodeArg = *params.ExitCode
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status = ?, normalized_record_json = ?, failure_json = ?, exit_code = ?, finished_at = ?
		 WHERE id = ? AND status = 'running'`,
		string(params.Status), normalizedArg, failureArg, exitCodeArg, finishedAt, params.JobID,
	)
	if err != nil {
		return fmt.Errorf("complete job: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve completed job: %w", err)
	}
	if affected != 1 {
		return model.ErrInvalidJobState
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_tokens WHERE job_id = ?`, params.JobID); err != nil {
		return fmt.Errorf("invalidate job tokens: %w", err)
	}

	metadata := map[string]any{
		"jobId":         params.JobID,
		"status":        string(params.Status),
		"artifactCount": len(params.Artifacts),
		"workflowName":  job.WorkflowName,
		"executor":      job.Executor,
		"commitSha":     job.CommitSHA,
	}
	if params.ExitCode != nil {
		metadata["exitCode"] = *params.ExitCode
	}
	if params.Failure != nil {
		metadata["failureCode"] = params.Failure.Code
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:          "job.completed",
		ActorCredential: fmt.Sprintf("runner:%d", params.RunnerID),
		ScopeType:       audit.ScopeRepo,
		ScopeID:         audit.Ptr(job.RepoID),
		Origin:          params.Origin,
		IPAddress:       params.IPAddress,
		Metadata:        metadata,
		CreatedAt:       now,
	}); err != nil {
		return err
	}
	if params.RecordPackage != nil {
		if _, err := insertRecordPackageTx(ctx, tx, job, params.RunnerID, *params.RecordPackage, now, params.Origin, params.IPAddress); err != nil {
			return err
		}
	}
	if err := releaseQuotaReservationsForObjectsTx(ctx, tx, projectID, quotaObjects); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit job completion: %w", err)
	}
	return nil
}

func normalizeAdapterList(adapters []string) []string {
	seen := make(map[string]struct{}, len(adapters))
	normalized := make([]string, 0, len(adapters))
	for _, adapter := range adapters {
		trimmed := strings.TrimSpace(adapter)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		normalized = append(normalized, trimmed)
	}
	sort.Strings(normalized)
	return normalized
}

// ListArtifactsByJob returns a job's artifacts ordered deterministically by name.
func (s *Store) ListArtifactsByJob(ctx context.Context, jobID int64) ([]model.Artifact, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, job_id, repo_id, commit_sha, name, content_type, size_bytes, storage_key, sha256, created_at
		 FROM artifacts WHERE job_id = ? ORDER BY name ASC`, jobID,
	)
	if err != nil {
		return nil, fmt.Errorf("list job artifacts: %w", err)
	}
	defer rows.Close()
	artifacts := make([]model.Artifact, 0)
	for rows.Next() {
		var artifact model.Artifact
		if err := rows.Scan(
			&artifact.ID, &artifact.JobID, &artifact.RepoID, &artifact.CommitSHA, &artifact.Name,
			&artifact.ContentType, &artifact.SizeBytes, &artifact.StorageKey, &artifact.SHA256, &artifact.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan artifact: %w", err)
		}
		artifacts = append(artifacts, artifact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate artifacts: %w", err)
	}
	return artifacts, nil
}
