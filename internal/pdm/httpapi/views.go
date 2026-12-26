package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/service"
)

var repoViewQueryParams = map[string]struct{}{
	"view": {}, "limit": {}, "offset": {}, "status": {}, "priority": {}, "owner_team": {},
	"date_from": {}, "date_to": {},
}

var workItemViewQueryParams = map[string]struct{}{
	"view": {}, "limit": {}, "offset": {}, "kind": {}, "state": {}, "issue_type": {},
	"card_status": {}, "priority": {}, "assignee": {}, "owner_team": {}, "label": {},
	"repo_id": {}, "date_from": {}, "date_to": {},
}

func (h *Handler) getProjectView(w http.ResponseWriter, r *http.Request) {
	level := strings.TrimSpace(r.PathValue("kind"))
	allowed := repoViewQueryParams
	if level == "work-items" {
		allowed = workItemViewQueryParams
	}
	values := map[string]string{}
	for key, list := range r.URL.Query() {
		if _, ok := allowed[key]; !ok {
			writeError(w, http.StatusBadRequest, "invalid_view_filter", "unknown view query filter: "+key)
			return
		}
		if len(list) != 1 {
			writeError(w, http.StatusBadRequest, "invalid_view_filter", "view query filter must have one value: "+key)
			return
		}
		values[key] = strings.TrimSpace(list[0])
	}
	view := strings.TrimSpace(r.PathValue("view"))
	if pathView := view; pathView != "" {
		if queryView := values["view"]; queryView != "" && queryView != pathView {
			writeError(w, http.StatusBadRequest, "invalid_view_filter", "view path and query parameter disagree")
			return
		}
		view = pathView
	} else {
		view = values["view"]
	}
	if view == "" {
		view = "board"
	}
	filter := service.ProjectViewFilter{
		Status: values["status"], Priority: values["priority"], OwnerTeam: values["owner_team"],
		CardStatus: values["card_status"], Assignee: values["assignee"], Label: values["label"],
		Kind: values["kind"], State: values["state"], IssueType: values["issue_type"],
		DateFrom: values["date_from"], DateTo: values["date_to"],
	}
	if raw := values["limit"]; raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 || value > 200 {
			writeError(w, http.StatusBadRequest, "invalid_view_filter", "limit must be between 1 and 200")
			return
		}
		filter.Limit = value
	}
	if raw := values["offset"]; raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_view_filter", "offset must be an integer")
			return
		}
		filter.Offset = value
	}
	if raw := values["repo_id"]; raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || value <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_view_filter", "repo_id must be a positive integer")
			return
		}
		filter.RepoID = value
	}
	response, err := h.service.GetProjectView(r.Context(), requestActor(r), r.PathValue("project"), level, view, filter)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, response)
}
