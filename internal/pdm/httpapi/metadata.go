package httpapi

import (
	"encoding/json"
	"net/http"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func (h *Handler) getRepositoryMetadata(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	metadata, err := h.service.GetRepositoryMetadata(r.Context(), requestActor(r), repoID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, metadata)
}

func (h *Handler) patchRepositoryMetadata(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var raw map[string]json.RawMessage
	if err := decodeJSON(w, r, &raw); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	fields := raw
	if len(raw) == 1 {
		if wrapped, exists := raw["fields"]; exists {
			var nested map[string]json.RawMessage
			if err := json.Unmarshal(wrapped, &nested); err == nil && nested != nil {
				fields = nested
			}
		}
	}
	metadata, err := h.service.UpdateRepositoryMetadata(r.Context(), requestActor(r), repoID, service.UpdateRepositoryMetadataInput{Fields: fields}, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, metadata)
}
