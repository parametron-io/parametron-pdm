package httpapi

import (
	"net/http"

	"parametron/internal/pdm/service"
)

func (h *Handler) listProjectTeams(w http.ResponseWriter, r *http.Request) {
	result, err := h.service.ListProjectTeams(r.Context(), requestActor(r), r.PathValue("project"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getApprovalSettings(w http.ResponseWriter, r *http.Request) {
	result, err := h.service.EffectiveApprovalPolicy(r.Context(), requestActor(r), r.PathValue("project"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) updateApprovalSettings(w http.ResponseWriter, r *http.Request) {
	var req service.ApprovalSettingsUpdateInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.UpdateApprovalSettings(r.Context(), requestActor(r), r.PathValue("project"), req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
