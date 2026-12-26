package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func parseOptionalBoolQuery(r *http.Request, key string) (value bool, present bool, err error) {
	raw, ok := r.URL.Query()[key]
	if !ok {
		return false, false, nil
	}
	switch strings.ToLower(strings.TrimSpace(raw[0])) {
	case "true":
		return true, true, nil
	case "false":
		return false, true, nil
	default:
		return false, false, model.NewError("invalid_request", key+" must be true or false")
	}
}

func parseLifecycleDeleteInput(r *http.Request) (service.LifecycleDeleteInput, error) {
	if err := rejectUnknownQuery(r, map[string]bool{"confirm": true, "force": true}); err != nil {
		return service.LifecycleDeleteInput{}, err
	}
	confirm, _, err := parseOptionalBoolQuery(r, "confirm")
	if err != nil {
		return service.LifecycleDeleteInput{}, err
	}
	force, _, err := parseOptionalBoolQuery(r, "force")
	if err != nil {
		return service.LifecycleDeleteInput{}, err
	}
	if r.Body != nil {
		data, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			return service.LifecycleDeleteInput{}, model.NewError("invalid_request", "request body could not be read")
		}
		if len(bytes.TrimSpace(data)) > 0 {
			var body struct {
				Confirm *bool `json:"confirm,omitempty"`
				Force   *bool `json:"force,omitempty"`
			}
			decoder := json.NewDecoder(bytes.NewReader(data))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&body); err != nil {
				return service.LifecycleDeleteInput{}, model.NewError("invalid_request", "request body must be a valid JSON object")
			}
			if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
				return service.LifecycleDeleteInput{}, model.NewError("invalid_request", "request body must contain a single JSON value")
			}
			if body.Confirm != nil {
				confirm = *body.Confirm
			}
			if body.Force != nil {
				force = *body.Force
			}
		}
	}
	return service.LifecycleDeleteInput{Confirm: confirm, Force: force}, nil
}

func (h *Handler) updateProject(w http.ResponseWriter, r *http.Request) {
	var req service.UpdateProjectInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	project, err := h.service.UpdateProject(r.Context(), requestActor(r), r.PathValue("project"), req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, project)
}

func (h *Handler) archiveProject(w http.ResponseWriter, r *http.Request) {
	project, err := h.service.ArchiveProject(r.Context(), requestActor(r), r.PathValue("project"), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, project)
}

func (h *Handler) unarchiveProject(w http.ResponseWriter, r *http.Request) {
	project, err := h.service.UnarchiveProject(r.Context(), requestActor(r), r.PathValue("project"), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, project)
}

func (h *Handler) deleteProject(w http.ResponseWriter, r *http.Request) {
	input, err := parseLifecycleDeleteInput(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.DeleteProject(r.Context(), requestActor(r), r.PathValue("project"), input, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) updateRepository(w http.ResponseWriter, r *http.Request) {
	var req service.UpdateRepositoryInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	repository, err := h.service.UpdateRepository(r.Context(), requestActor(r), r.PathValue("project"), r.PathValue("repo"), req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, repository)
}

func (h *Handler) archiveRepository(w http.ResponseWriter, r *http.Request) {
	repository, err := h.service.ArchiveRepository(r.Context(), requestActor(r), r.PathValue("project"), r.PathValue("repo"), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, repository)
}

func (h *Handler) unarchiveRepository(w http.ResponseWriter, r *http.Request) {
	repository, err := h.service.UnarchiveRepository(r.Context(), requestActor(r), r.PathValue("project"), r.PathValue("repo"), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, repository)
}

func (h *Handler) deleteRepository(w http.ResponseWriter, r *http.Request) {
	input, err := parseLifecycleDeleteInput(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.DeleteRepository(r.Context(), requestActor(r), r.PathValue("project"), r.PathValue("repo"), input, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
