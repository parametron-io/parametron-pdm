package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func (h *Handler) createWebhookEndpoint(w http.ResponseWriter, r *http.Request) {
	var req service.CreateWebhookEndpointInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	projectSlug := r.PathValue("project")
	endpoint, err := h.service.CreateWebhookEndpoint(r.Context(), requestActor(r), projectSlug, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/projects/"+projectSlug+"/webhooks/"+endpoint.Slug)
	writeJSON(w, http.StatusCreated, endpoint)
}

func (h *Handler) listWebhookEndpoints(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	for key := range query {
		if key != "limit" && key != "offset" {
			writeError(w, http.StatusBadRequest, "invalid_request", "unknown webhook list query parameter: "+key)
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
	result, err := h.service.ListWebhookEndpoints(r.Context(), requestActor(r), r.PathValue("project"), limit, offset)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if result.Endpoints == nil {
		result.Endpoints = []model.WebhookEndpoint{}
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getWebhookEndpoint(w http.ResponseWriter, r *http.Request) {
	endpoint, err := h.service.GetWebhookEndpoint(r.Context(), requestActor(r), r.PathValue("project"), r.PathValue("slug"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, endpoint)
}

func (h *Handler) patchWebhookEndpoint(w http.ResponseWriter, r *http.Request) {
	var req service.UpdateWebhookEndpointInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	endpoint, err := h.service.UpdateWebhookEndpoint(r.Context(), requestActor(r), r.PathValue("project"), r.PathValue("slug"), req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, endpoint)
}

func (h *Handler) deleteWebhookEndpoint(w http.ResponseWriter, r *http.Request) {
	endpoint, err := h.service.DeleteWebhookEndpoint(r.Context(), requestActor(r), r.PathValue("project"), r.PathValue("slug"), requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, endpoint)
}
