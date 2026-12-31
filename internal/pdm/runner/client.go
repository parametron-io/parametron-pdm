package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"parametron/internal/pdm/model"
)

// APIError is a PDM protocol error response.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("pdm api error (%d): %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("pdm api error (%d): %s", e.Status, e.Message)
}

// RegistrationRequest is the runner registration payload.
type RegistrationRequest struct {
	Name          string             `json:"name,omitempty"`
	OS            string             `json:"os"`
	EngineVersion string             `json:"engine_version"`
	Adapters      []string           `json:"adapters"`
	Capabilities  []string           `json:"capabilities,omitempty"`
	LicenseSlots  int                `json:"license_slots"`
	Scope         string             `json:"scope,omitempty"`
	Protocol      *int               `json:"protocol,omitempty"`
	Version       string             `json:"version,omitempty"`
	CADVersion    string             `json:"cad_version,omitempty"`
	Check         *model.RunnerCheck `json:"check,omitempty"`
}

// Registration is the PDM runner registration response.
type Registration struct {
	ID              int64    `json:"id"`
	ProjectID       *int64   `json:"project_id,omitempty"`
	Name            string   `json:"name"`
	OS              string   `json:"os"`
	EngineVersion   string   `json:"engine_version"`
	Adapters        []string `json:"adapters"`
	LicenseSlots    int      `json:"license_slots"`
	Status          string   `json:"status"`
	LastHeartbeatAt string   `json:"last_heartbeat_at,omitempty"`
	StateChangedAt  string   `json:"state_changed_at,omitempty"`
	CreatedAt       string   `json:"created_at"`
	RunnerToken     string   `json:"runner_token,omitempty"`
	StorageOrigin   *string  `json:"storage_origin,omitempty"`
}

// JoinResponse is the PDM response for POST /api/v1/runner/join.
type JoinResponse struct {
	RunnerID int64  `json:"runner_id"`
	Name     string `json:"name"`
	Scope    string `json:"scope"`
}

// HeartbeatResponse is the PDM response for POST /api/v1/runner/heartbeat.
type HeartbeatResponse struct {
	CheckRequested bool `json:"check_requested"`
}

// WorkspaceFile is one file to download into the job workspace.
type WorkspaceFile struct {
	Path        string `json:"path"`
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	DownloadURL string `json:"download_url"`
}

// PickedJob is one assigned job returned by tasks/pick.
type PickedJob struct {
	ID             int64               `json:"id"`
	RepoID         int64               `json:"repo_id"`
	CommitSHA      string              `json:"commit_sha"`
	WorkflowName   string              `json:"workflow_name"`
	TriggerEvent   string              `json:"trigger_event"`
	Executor       string              `json:"executor"`
	JobDefinition  model.JobDefinition `json:"job_definition"`
	JobToken       string              `json:"job_token"`
	TokenExpiresAt string              `json:"token_expires_at"`
	Workspace      struct {
		BaseCommitSHA string          `json:"base_commit_sha"`
		Files         []WorkspaceFile `json:"files"`
	} `json:"workspace"`
}

// PickResponse is the tasks/pick response envelope.
type PickResponse struct {
	Job *PickedJob `json:"job"`
}

// UploadTarget is a presigned artifact upload target.
type UploadTarget struct {
	SHA256         string `json:"sha256"`
	SizeBytes      int64  `json:"size_bytes"`
	UploadURL      string `json:"upload_url"`
	ExpiresAt      string `json:"expires_at"`
	AlreadyPresent bool   `json:"already_present"`
}

// Failure describes an explicit job failure reported to PDM.
type Failure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	LogTail string `json:"log_tail,omitempty"`
}

// ArtifactDescriptor describes one uploaded artifact.
type ArtifactDescriptor struct {
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256"`
}

// Completion is the runner job completion payload.
type Completion struct {
	Status           string                     `json:"status"`
	ExitCode         int                        `json:"exit_code"`
	Failure          *Failure                   `json:"failure,omitempty"`
	NormalizedRecord json.RawMessage            `json:"normalized_record,omitempty"`
	Artifacts        []ArtifactDescriptor       `json:"artifacts,omitempty"`
	RecordPackage    *model.RecordPackageUpload `json:"record_package,omitempty"`
}

// Client speaks the PDM runner protocol over outbound HTTP.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	// TransferIdleTimeout bounds how long a single transfer may make no
	// progress before it is aborted. Zero uses DefaultTransferIdleTimeout.
	TransferIdleTimeout time.Duration
	transferRetryDelays []time.Duration
}

func (c *Client) endpoint(path string) string {
	return strings.TrimRight(c.BaseURL, "/") + path
}

func (c *Client) resolveURL(raw string) string {
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	if strings.HasPrefix(raw, "/") {
		return strings.TrimRight(c.BaseURL, "/") + raw
	}
	return strings.TrimRight(c.BaseURL, "/") + "/" + raw
}

func (c *Client) doJSON(ctx context.Context, method, path, token string, in, out any) error {
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.endpoint(path), body)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if in != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := c.httpClient().Do(request)
	if err != nil {
		return fmt.Errorf("call %s %s: %w", method, path, err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var envelope struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(payload, &envelope)
		return &APIError{Status: response.StatusCode, Code: envelope.Error.Code, Message: envelope.Error.Message}
	}
	if out != nil && len(bytes.TrimSpace(payload)) > 0 {
		if err := json.Unmarshal(payload, out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{}
}

// Join exchanges a one-time join key and runner-generated token with PDM.
func (c *Client) Join(ctx context.Context, joinKey, token string) (JoinResponse, error) {
	var response JoinResponse
	payload := map[string]any{"join_key": joinKey, "token": token}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/runner/join", "", payload, &response); err != nil {
		return JoinResponse{}, err
	}
	return response, nil
}

// Register registers or updates this runner on PDM.
func (c *Client) Register(ctx context.Context, request RegistrationRequest) (Registration, error) {
	var registration Registration
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/runner/register", c.Token, request, &registration); err != nil {
		return Registration{}, err
	}
	return registration, nil
}

// Heartbeat reports runner liveness.
func (c *Client) Heartbeat(ctx context.Context, runnerID int64) error {
	_, err := c.HeartbeatWithCheck(ctx, runnerID, nil)
	return err
}

// HeartbeatWithCheck reports runner liveness and an optional self-check result.
func (c *Client) HeartbeatWithCheck(ctx context.Context, runnerID int64, check *model.RunnerCheck) (HeartbeatResponse, error) {
	payload := map[string]any{"runner_id": runnerID}
	if check != nil {
		payload["check"] = check
	}
	var response HeartbeatResponse
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/runner/heartbeat", c.Token, payload, &response); err != nil {
		return HeartbeatResponse{}, err
	}
	return response, nil
}

// Pick requests one assignable job for this runner.
func (c *Client) Pick(ctx context.Context, runnerID int64) (*PickedJob, error) {
	var response PickResponse
	payload := map[string]any{"runner_id": runnerID}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/runner/tasks/pick", c.Token, payload, &response); err != nil {
		return nil, err
	}
	return response.Job, nil
}

// CreateArtifactUploadTarget requests a presigned PUT target using the job-scoped token.
func (c *Client) CreateArtifactUploadTarget(ctx context.Context, jobID int64, jobToken, sha256 string, sizeBytes int64) (UploadTarget, error) {
	var target UploadTarget
	payload := map[string]any{"sha256": sha256, "size_bytes": sizeBytes}
	path := fmt.Sprintf("/api/v1/runner/jobs/%d/objects", jobID)
	if err := c.doJSON(ctx, http.MethodPost, path, jobToken, payload, &target); err != nil {
		return UploadTarget{}, err
	}
	return target, nil
}

// Complete reports the terminal job outcome using the job-scoped token.
func (c *Client) Complete(ctx context.Context, jobID int64, jobToken string, completion Completion) error {
	path := fmt.Sprintf("/api/v1/runner/jobs/%d/complete", jobID)
	return c.doJSON(ctx, http.MethodPost, path, jobToken, completion, nil)
}
