package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func parseAdminPageLimit(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || value < 1 || value > service.AdminPageLimitMax {
		return 0, errors.New("limit must be between 1 and 200")
	}
	return value, nil
}

func parseAdminBefore(raw string) (int64, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value <= 0 {
		return 0, errors.New("before must be a positive integer")
	}
	return value, nil
}

func parseAdminJobsQuery(r *http.Request) (service.AdminJobsQuery, error) {
	query := r.URL.Query()
	for key := range query {
		if key != "limit" && key != "before" && key != "status" {
			return service.AdminJobsQuery{}, model.NewError("invalid_request", "unknown jobs query parameter: "+key)
		}
	}
	limit, err := parseAdminPageLimit(query.Get("limit"))
	if err != nil {
		return service.AdminJobsQuery{}, model.NewError("invalid_request", err.Error())
	}
	before, err := parseAdminBefore(query.Get("before"))
	if err != nil {
		return service.AdminJobsQuery{}, model.NewError("invalid_request", err.Error())
	}
	return service.AdminJobsQuery{Limit: limit, Before: before, Status: query.Get("status")}, nil
}

func (h *Handler) listAdminJobs(w http.ResponseWriter, r *http.Request) {
	query, err := parseAdminJobsQuery(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.ListAdminJobs(r.Context(), requestActor(r), query)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func parseAdminActivityQuery(r *http.Request) (service.AdminActivityQuery, error) {
	query := r.URL.Query()
	for key := range query {
		if key != "limit" && key != "before" && key != "group" && key != "q" {
			return service.AdminActivityQuery{}, model.NewError("invalid_request", "unknown activity query parameter: "+key)
		}
	}
	limit, err := parseAdminPageLimit(query.Get("limit"))
	if err != nil {
		return service.AdminActivityQuery{}, model.NewError("invalid_request", err.Error())
	}
	before, err := parseAdminBefore(query.Get("before"))
	if err != nil {
		return service.AdminActivityQuery{}, model.NewError("invalid_request", err.Error())
	}
	group := strings.ToLower(strings.TrimSpace(query.Get("group")))
	switch group {
	case "", "users", "projects", "server":
	default:
		return service.AdminActivityQuery{}, model.NewError("invalid_request", "group must be users, projects, or server")
	}
	search := strings.TrimSpace(query.Get("q"))
	if len(search) > service.AdminActivitySearchMax || strings.ContainsAny(search, "\r\n\x00") {
		return service.AdminActivityQuery{}, model.NewError("invalid_request", "q is invalid")
	}
	return service.AdminActivityQuery{Limit: limit, Before: before, Group: group, Search: search}, nil
}

func (h *Handler) listAdminActivity(w http.ResponseWriter, r *http.Request) {
	query, err := parseAdminActivityQuery(r)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.ListAdminActivity(r.Context(), requestActor(r), query)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
