package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func parseAdminWebhookID(r *http.Request) (int64, bool) {
	value, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}

func (h *Handler) listAdminWebhooks(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	for key := range r.URL.Query() {
		writeError(w, http.StatusBadRequest, "invalid_request", "unknown webhook list query parameter: "+key)
		return
	}
	result, err := h.service.ListAdminWebhooks(r.Context(), requestActor(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

type adminCreateWebhookRequest struct {
	Name    string   `json:"name"`
	URL     string   `json:"url"`
	Events  []string `json:"events"`
	Secret  string   `json:"secret,omitempty"`
	Enabled *bool    `json:"enabled,omitempty"`
}

func (h *Handler) createAdminWebhook(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	var req adminCreateWebhookRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	created, err := h.service.CreateAdminWebhook(r.Context(), requestActor(r), service.CreateAdminWebhookInput{
		Name: req.Name, URL: req.URL, Events: req.Events, Secret: req.Secret, Enabled: req.Enabled,
	}, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/admin/webhooks/"+strconv.FormatInt(created.ID, 10))
	writeJSON(w, http.StatusCreated, created)
}

type adminUpdateWebhookRequest struct {
	Name    *string         `json:"name"`
	URL     *string         `json:"url"`
	Events  *[]string       `json:"events"`
	Secret  json.RawMessage `json:"secret"`
	Enabled *bool           `json:"enabled"`
}

func (h *Handler) updateAdminWebhook(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	id, ok := parseAdminWebhookID(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req adminUpdateWebhookRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	input := service.UpdateAdminWebhookInput{
		Name: req.Name, URL: req.URL, Events: req.Events, Enabled: req.Enabled,
	}
	if trimmed := bytes.TrimSpace(req.Secret); len(trimmed) > 0 {
		input.SecretSet = true
		if string(trimmed) != "null" {
			var secret string
			if err := json.Unmarshal(trimmed, &secret); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request", "secret must be a string or null")
				return
			}
			input.Secret = &secret
		}
	}
	updated, err := h.service.UpdateAdminWebhook(r.Context(), requestActor(r), id, input, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) deleteAdminWebhook(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	id, ok := parseAdminWebhookID(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	deleted, err := h.service.DeleteAdminWebhook(r.Context(), requestActor(r), id, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deleted)
}

func (h *Handler) testAdminWebhook(w http.ResponseWriter, r *http.Request) {
	if !requestActor(r).IsInstanceAdmin {
		writeServiceError(w, model.ErrForbidden)
		return
	}
	id, ok := parseAdminWebhookID(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	result, err := h.service.TestAdminWebhook(r.Context(), requestActor(r), id, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
