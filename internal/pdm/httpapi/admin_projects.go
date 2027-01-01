package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func parseAdminProjectListQuery(r *http.Request) (limit, offset int, err error) {
	for key := range r.URL.Query() {
		if key != "limit" && key != "offset" {
			return 0, 0, model.NewError("invalid_request", "unknown project list query parameter: "+key)
		}
	}
	limit = 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		value, parseErr := strconv.Atoi(raw)
		if parseErr != nil || value <= 0 || value > 1000 {
			return 0, 0, model.NewError("invalid_request", "limit must be between 1 and 1000")
		}
		limit = value
	}
	offset = 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		value, parseErr := strconv.Atoi(raw)
		if parseErr != nil || value < 0 {
			return 0, 0, model.NewError("invalid_request", "offset must be zero or positive")
		}
		offset = value
	}
	return limit, offset, nil
}

func (h *Handler) listAdminProjects(w http.ResponseWriter, r *http.Request) {
	limit, offset, err := parseAdminProjectListQuery(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.ListAdminProjects(r.Context(), requestActor(r), limit, offset)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getAdminProject(w http.ResponseWriter, r *http.Request) {
	result, err := h.service.GetAdminProjectDetail(r.Context(), requestActor(r), r.PathValue("project"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type adminUpdateProjectRequest struct {
	Name              *string               `json:"name,omitempty"`
	Visibility        *string               `json:"visibility,omitempty"`
	OwnerID           *int64                `json:"owner_id,omitempty"`
	StorageLimitBytes service.OptionalLimit `json:"storage_limit_bytes"`
	MaxRepositories   service.OptionalLimit `json:"max_repositories"`
}

func (h *Handler) updateAdminProject(w http.ResponseWriter, r *http.Request) {
	var req adminUpdateProjectRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.AdminUpdateProject(r.Context(), requestActor(r), r.PathValue("project"), service.AdminUpdateProjectInput{
		Name: req.Name, Visibility: req.Visibility, OwnerID: req.OwnerID,
		StorageLimitBytes: req.StorageLimitBytes, MaxRepositories: req.MaxRepositories,
	}, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) releaseAdminProjectRepositoryLocks(w http.ResponseWriter, r *http.Request) {
	var req service.AdminReleaseRepositoryLocksInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if err := h.service.AdminReleaseRepositoryLocks(r.Context(), requestActor(r),
		r.PathValue("project"), r.PathValue("repo"), req, requestMeta(r)); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"released": true})
}
