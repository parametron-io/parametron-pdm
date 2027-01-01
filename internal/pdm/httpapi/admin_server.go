package httpapi

import (
	"net/http"

	"parametron/internal/pdm/model"
)

func (h *Handler) getAdminServer(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	status := h.service.GetAdminServerStatus(r.Context())
	status.Version = Version
	status.Commit = Commit
	status.BuiltAt = BuiltAt
	writeJSON(w, http.StatusOK, status)
}

func (h *Handler) testAdminServerStorage(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	result, err := h.service.TestAdminServerStorage(r.Context(), requestActor(r), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type adminServerEmailTestRequest struct {
	To string `json:"to"`
}

func (h *Handler) testAdminServerEmail(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	var req adminServerEmailTestRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.TestAdminServerEmail(r.Context(), requestActor(r), req.To, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
