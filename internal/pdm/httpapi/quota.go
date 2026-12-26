package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
)

func (h *Handler) getProjectStorageQuota(w http.ResponseWriter, r *http.Request) {
	usage, err := h.service.GetProjectStorageQuota(r.Context(), requestActor(r), r.PathValue("project"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, usage)
}

func (h *Handler) patchProjectStorageQuota(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if err := decodeJSON(w, r, &raw); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if len(raw) != 1 {
		writeError(w, http.StatusBadRequest, "invalid_request", "body must contain only storage_quota_bytes")
		return
	}
	value, ok := raw["storage_quota_bytes"]
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "storage_quota_bytes is required")
		return
	}
	var quota *int64
	if strings.TrimSpace(string(value)) != "null" {
		var parsed int64
		if err := json.Unmarshal(value, &parsed); err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "storage_quota_bytes must be null or a non-negative integer")
			return
		}
		quota = &parsed
	}
	usage, err := h.service.UpdateProjectStorageQuota(r.Context(), requestActor(r), r.PathValue("project"), quota, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, usage)
}
