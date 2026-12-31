package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

type runnersResponse struct {
	Runners       []model.Runner `json:"runners"`
	Total         int            `json:"total"`
	Limit         int            `json:"limit"`
	Offset        int            `json:"offset"`
	RunnerImage   string         `json:"runner_image"`
	StorageOrigin *string        `json:"storage_origin"`
}

func runnerImage() string {
	version := strings.TrimSpace(Version)
	if version == "" {
		version = "dev"
	}
	return "ghcr.io/parametron-io/parametron-runner:" + version
}

type runnerCredentialsResponse struct {
	Credentials []model.RunnerCredential `json:"credentials"`
}

type runnerCredentialLabelRequest struct {
	Label string `json:"label,omitempty"`
}

type runnerCredentialRevokeResponse struct {
	RunnerID     int64 `json:"runner_id"`
	RevokedCount int   `json:"revoked_count"`
}

type jobActionRequest struct {
	Reason string `json:"reason,omitempty"`
}

func parseRunnerID(r *http.Request) (int64, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}

func (h *Handler) enrollRunner(w http.ResponseWriter, r *http.Request) {
	var req service.RunnerEnrollmentInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	enrollment, err := h.service.EnrollRunner(r.Context(), requestActor(r), req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/runners/"+strconv.FormatInt(enrollment.Runner.ID, 10))
	writeJSON(w, http.StatusCreated, enrollment)
}

func (h *Handler) createRunnerJoinKey(w http.ResponseWriter, r *http.Request) {
	var req service.CreateRunnerJoinKeyInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	issue, err := h.service.CreateRunnerJoinKey(r.Context(), requestActor(r), req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/runners/"+strconv.FormatInt(issue.Runner.ID, 10))
	writeJSON(w, http.StatusCreated, issue)
}

func (h *Handler) replaceRunnerJoinKey(w http.ResponseWriter, r *http.Request) {
	runnerID, ok := parseRunnerID(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	issue, err := h.service.ReplaceRunnerJoinKey(r.Context(), requestActor(r), runnerID, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, issue)
}

func (h *Handler) joinRunner(w http.ResponseWriter, r *http.Request) {
	var req service.JoinRunnerInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.JoinRunner(r.Context(), req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) requestRunnerCheck(w http.ResponseWriter, r *http.Request) {
	runnerID, ok := parseRunnerID(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	runner, err := h.service.RequestRunnerCheck(r.Context(), requestActor(r), runnerID, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, runner)
}

func (h *Handler) listRunners(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	for key := range query {
		if key != "limit" && key != "offset" {
			writeError(w, http.StatusBadRequest, "invalid_request", "unknown runner list query parameter: "+key)
			return
		}
	}
	limit := 0
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 || value > 200 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be between 1 and 200")
			return
		}
		limit = value
	}
	offset := 0
	if raw := strings.TrimSpace(query.Get("offset")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "offset must be zero or positive")
			return
		}
		offset = value
	}
	runners, total, err := h.service.ListRunners(r.Context(), requestActor(r), limit, offset)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if limit == 0 {
		limit = 50
	}
	writeJSON(w, http.StatusOK, runnersResponse{
		Runners:       runners,
		Total:         total,
		Limit:         limit,
		Offset:        offset,
		RunnerImage:   runnerImage(),
		StorageOrigin: h.service.StorageOrigin(),
	})
}

func (h *Handler) getRunner(w http.ResponseWriter, r *http.Request) {
	runnerID, ok := parseRunnerID(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	runner, err := h.service.GetRunner(r.Context(), requestActor(r), runnerID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runner)
}

func (h *Handler) rotateRunnerCredential(w http.ResponseWriter, r *http.Request) {
	runnerID, ok := parseRunnerID(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req runnerCredentialLabelRequest
	if r.ContentLength > 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	issue, err := h.service.RotateRunnerCredential(r.Context(), requestActor(r), runnerID, req.Label, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, issue)
}

func (h *Handler) listRunnerCredentials(w http.ResponseWriter, r *http.Request) {
	runnerID, ok := parseRunnerID(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	credentials, err := h.service.ListRunnerCredentials(r.Context(), requestActor(r), runnerID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runnerCredentialsResponse{Credentials: credentials})
}

func (h *Handler) revokeRunnerCredentials(w http.ResponseWriter, r *http.Request) {
	runnerID, ok := parseRunnerID(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	count, err := h.service.RevokeRunnerCredentials(r.Context(), requestActor(r), runnerID, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runnerCredentialRevokeResponse{RunnerID: runnerID, RevokedCount: count})
}

func (h *Handler) revokeRunner(w http.ResponseWriter, r *http.Request) {
	runnerID, ok := parseRunnerID(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	runner, err := h.service.RevokeRunner(r.Context(), requestActor(r), runnerID, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, runner)
}

func (h *Handler) cancelJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := jobIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req jobActionRequest
	if r.ContentLength > 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	job, err := h.service.CancelJob(r.Context(), requestActor(r), jobID, req.Reason, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (h *Handler) retryJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := jobIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req jobActionRequest
	if r.ContentLength > 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	job, err := h.service.RetryJob(r.Context(), requestActor(r), jobID, req.Reason, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}
