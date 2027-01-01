package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func (h *Handler) listAdminTasks(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	result, err := h.service.GetAdminTasks(r.Context(), requestActor(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) runAdminTask(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	taskID := r.PathValue("id")
	if err := h.service.RunAdminTask(r.Context(), requestActor(r), taskID, requestMeta(r)); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{})
}

type putAdminTaskScheduleRequest struct {
	Every *string         `json:"every"`
	At    *string         `json:"at"`
	Keep  json.RawMessage `json:"keep"`
}

func (h *Handler) putAdminTaskSchedule(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	taskID := r.PathValue("id")
	var req putAdminTaskScheduleRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	input := service.TaskScheduleInput{}
	if req.Every != nil {
		input.Every = *req.Every
	}
	if req.At != nil {
		input.At = *req.At
	}
	if len(bytes.TrimSpace(req.Keep)) > 0 && string(bytes.TrimSpace(req.Keep)) != "null" {
		keep, err := parseWholeIntValue(req.Keep)
		if err != nil {
			writeServiceError(w, model.NewErrorWithDetails("invalid_request", "keep must be a whole number between 1 and 30", map[string]any{"field": "keep"}))
			return
		}
		input.Keep = &keep
	}
	task, err := h.service.UpdateAdminTaskSchedule(r.Context(), requestActor(r), taskID, input, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, task)
}
