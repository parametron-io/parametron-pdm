package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

type auditEventsResponse struct {
	Events []model.AuditEvent `json:"events"`
	Total  int                `json:"total"`
	Limit  int                `json:"limit"`
	Offset int                `json:"offset"`
}

var auditFilenameUnsafe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeAuditFilename(slug string) string {
	safe := strings.Trim(auditFilenameUnsafe.ReplaceAllString(strings.TrimSpace(slug), "-"), "-._")
	if safe == "" {
		return "project"
	}
	return safe
}

func parseAuditEventQuery(r *http.Request, export bool) (service.AuditEventQuery, string, error) {
	query := r.URL.Query()
	allowed := map[string]bool{
		"action": true, "scope": true, "scope_type": true, "scope_id": true,
		"limit": true, "offset": true, "format": true,
	}
	for key := range query {
		if !allowed[key] {
			return service.AuditEventQuery{}, "", model.NewError("invalid_request", "unknown audit query parameter: "+key)
		}
	}
	result := service.AuditEventQuery{Action: strings.TrimSpace(query.Get("action"))}
	scope := strings.ToLower(strings.TrimSpace(query.Get("scope")))
	scopeType := strings.ToLower(strings.TrimSpace(query.Get("scope_type")))
	if scope != "" && scopeType != "" && scope != scopeType {
		return service.AuditEventQuery{}, "", model.NewError("invalid_request", "scope and scope_type cannot conflict")
	}
	if scope == "" {
		scope = scopeType
	}
	result.ScopeType = scope
	if raw := strings.TrimSpace(query.Get("scope_id")); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value <= 0 {
			return service.AuditEventQuery{}, "", model.NewError("invalid_request", "scope_id must be a positive integer")
		}
		result.ScopeID = &value
	}
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 || value > service.AuditEventLimitMax {
			return service.AuditEventQuery{}, "", model.NewError("invalid_request", "limit must be between 1 and 1000")
		}
		result.Limit = value
	}
	if raw := strings.TrimSpace(query.Get("offset")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			return service.AuditEventQuery{}, "", model.NewError("invalid_request", "offset must be zero or positive")
		}
		result.Offset = value
	}
	format := strings.ToLower(strings.TrimSpace(query.Get("format")))
	if format == "" {
		if export || strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/x-ndjson") ||
			strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/jsonl") {
			format = "jsonl"
		} else {
			format = "json"
		}
	}
	if format != "json" && format != "jsonl" {
		return service.AuditEventQuery{}, "", model.NewError("invalid_request", "format must be json or jsonl")
	}
	if export && format != "jsonl" {
		return service.AuditEventQuery{}, "", model.NewError("invalid_request", "audit export endpoint returns jsonl only")
	}
	return result, format, nil
}

func (h *Handler) listProjectAuditEvents(w http.ResponseWriter, r *http.Request) {
	query, format, err := parseAuditEventQuery(r, false)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if format == "jsonl" {
		h.streamProjectAuditJSONL(w, r, query)
		return
	}
	events, total, err := h.service.QueryProjectAuditEvents(r.Context(), requestActor(r), r.PathValue("project"), query)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if events == nil {
		events = []model.AuditEvent{}
	}
	writeJSON(w, http.StatusOK, auditEventsResponse{
		Events: events, Total: total, Limit: query.Limit, Offset: query.Offset,
	})
}

func (h *Handler) exportProjectAuditEvents(w http.ResponseWriter, r *http.Request) {
	query, format, err := parseAuditEventQuery(r, true)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if format != "jsonl" {
		writeError(w, http.StatusBadRequest, "invalid_request", "audit export endpoint returns jsonl only")
		return
	}
	h.streamProjectAuditJSONL(w, r, query)
}

func (h *Handler) streamProjectAuditJSONL(w http.ResponseWriter, r *http.Request, query service.AuditEventQuery) {
	started := false
	filename := fmt.Sprintf(`attachment; filename="parametron-pdm-audit-%s.jsonl"`, safeAuditFilename(r.PathValue("project")))
	err := h.service.StreamProjectAuditEvents(r.Context(), requestActor(r), r.PathValue("project"), query,
		func() error {
			started = true
			w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
			w.Header().Set("Content-Disposition", filename)
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			return nil
		},
		func(event model.AuditEvent) error {
			line, marshalErr := json.Marshal(event)
			if marshalErr != nil {
				return marshalErr
			}
			line = append(line, '\n')
			if _, writeErr := w.Write(line); writeErr != nil {
				return writeErr
			}
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			return nil
		})
	if err != nil && !started {
		writeServiceError(w, err)
	}
}
