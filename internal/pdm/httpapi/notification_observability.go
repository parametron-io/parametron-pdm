package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func parsePositiveQueryID(r *http.Request, key string) (int64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0, model.NewError("invalid_request", key+" must be a positive integer")
	}
	return value, nil
}

func parseObservationPagination(r *http.Request) (int, int, error) {
	limit := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 || value > service.NotificationObservationLimitMax {
			return 0, 0, model.NewError("invalid_request", "limit must be between 1 and 200")
		}
		limit = value
	}
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			return 0, 0, model.NewError("invalid_request", "offset must be zero or positive")
		}
		offset = value
	}
	return limit, offset, nil
}

func (h *Handler) listProjectNotificationOutbox(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	allowed := map[string]bool{
		"status": true, "event_type": true, "endpoint_id": true, "limit": true, "offset": true,
	}
	for key := range query {
		if !allowed[key] {
			writeError(w, http.StatusBadRequest, "invalid_request", "unknown notification outbox query parameter: "+key)
			return
		}
	}
	endpointID, err := parsePositiveQueryID(r, "endpoint_id")
	if err != nil {
		writeServiceError(w, err)
		return
	}
	limit, offset, err := parseObservationPagination(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.ListNotificationOutboxObservations(r.Context(), requestActor(r), r.PathValue("project"), service.NotificationOutboxQuery{
		Status: query.Get("status"), EventType: query.Get("event_type"), EndpointID: endpointID, Limit: limit, Offset: offset,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) listProjectNotificationDeliveries(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	allowed := map[string]bool{
		"status": true, "event_type": true, "endpoint": true, "endpoint_slug": true,
		"endpoint_id": true, "outbox_id": true, "recipient_user_id": true, "limit": true, "offset": true,
	}
	for key := range query {
		if !allowed[key] {
			writeError(w, http.StatusBadRequest, "invalid_request", "unknown notification delivery query parameter: "+key)
			return
		}
	}
	endpointSlug := strings.TrimSpace(query.Get("endpoint"))
	aliasSlug := strings.TrimSpace(query.Get("endpoint_slug"))
	if endpointSlug != "" && aliasSlug != "" && endpointSlug != aliasSlug {
		writeError(w, http.StatusBadRequest, "invalid_request", "endpoint and endpoint_slug cannot conflict")
		return
	}
	if endpointSlug == "" {
		endpointSlug = aliasSlug
	}
	endpointID, err := parsePositiveQueryID(r, "endpoint_id")
	if err != nil {
		writeServiceError(w, err)
		return
	}
	outboxID, err := parsePositiveQueryID(r, "outbox_id")
	if err != nil {
		writeServiceError(w, err)
		return
	}
	recipientID, err := parsePositiveQueryID(r, "recipient_user_id")
	if err != nil {
		writeServiceError(w, err)
		return
	}
	limit, offset, err := parseObservationPagination(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.ListNotificationDeliveriesObservations(r.Context(), requestActor(r), r.PathValue("project"), service.NotificationDeliveryQuery{
		Status: query.Get("status"), EventType: query.Get("event_type"),
		EndpointID: endpointID, EndpointSlug: endpointSlug, OutboxID: outboxID, RecipientUserID: recipientID,
		Limit: limit, Offset: offset,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
