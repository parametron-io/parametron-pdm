package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

type notificationsResponse struct {
	Notifications []model.Notification `json:"notifications"`
}

func (h *Handler) listNotifications(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	filter := service.NotificationListFilter{}
	if raw := strings.TrimSpace(query.Get("project_id")); raw != "" {
		projectID, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || projectID <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "project_id must be a positive integer")
			return
		}
		filter.ProjectID = projectID
	}
	filter.EventType = strings.TrimSpace(query.Get("event_type"))
	if raw := strings.TrimSpace(query.Get("read")); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "read must be true or false")
			return
		}
		filter.Read = &value
	}
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 || value > 200 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be between 1 and 200")
			return
		}
		filter.Limit = value
	}
	if raw := strings.TrimSpace(query.Get("offset")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "offset must be zero or positive")
			return
		}
		filter.Offset = value
	}
	notifications, err := h.service.ListNotifications(r.Context(), requestActor(r), filter)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if notifications == nil {
		notifications = []model.Notification{}
	}
	writeJSON(w, http.StatusOK, notificationsResponse{Notifications: notifications})
}

func (h *Handler) markNotificationsRead(w http.ResponseWriter, r *http.Request) {
	var req service.MarkNotificationsReadInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.MarkNotificationsRead(r.Context(), requestActor(r), req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) streamNotifications(w http.ResponseWriter, r *http.Request) {
	actor := requestActor(r)
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "storage_failed", "streaming is not supported")
		return
	}
	channel, unsubscribe := h.service.SubscribeNotifications(actor.ID)
	defer unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case notification, ok := <-channel:
			if !ok {
				return
			}
			encoded, err := json.Marshal(notification)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: notification\ndata: %s\n\n", encoded)
			flusher.Flush()
		case <-heartbeat.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}
