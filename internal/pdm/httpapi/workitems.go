package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

type workItemsResponse struct {
	WorkItems []model.WorkItem `json:"work_items"`
}

type commentsResponse struct {
	Comments []model.WorkItemComment `json:"comments"`
}

func workItemNumberFromRequest(r *http.Request) (int, bool) {
	value, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}

func (h *Handler) listWorkItems(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	query := r.URL.Query()
	filter := service.WorkItemListFilter{
		Kind: query.Get("kind"), State: query.Get("state"), IssueType: query.Get("issue_type"),
		AttachmentPath: query.Get("attachment_path"), AttachmentContentType: query.Get("attachment_content_type"),
	}
	if raw, present := query["has_attachments"]; present {
		value := strings.ToLower(strings.TrimSpace(raw[0]))
		switch value {
		case "true":
			parsed := true
			filter.HasAttachments = &parsed
		case "false":
			parsed := false
			filter.HasAttachments = &parsed
		default:
			writeError(w, http.StatusBadRequest, "invalid_request", "has_attachments must be true or false")
			return
		}
	}
	items, err := h.service.ListWorkItems(r.Context(), requestActor(r), repoID, filter)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if items == nil {
		items = []model.WorkItem{}
	}
	writeJSON(w, http.StatusOK, workItemsResponse{WorkItems: items})
}

func (h *Handler) createWorkItem(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req service.CreateIssueInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	item, err := h.service.CreateIssue(r.Context(), requestActor(r), repoID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/repos/"+strconv.FormatInt(repoID, 10)+"/work-items/"+strconv.Itoa(item.Number))
	writeJSON(w, http.StatusCreated, item)
}

func (h *Handler) getWorkItem(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	number, ok := workItemNumberFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrWorkItemNotFound)
		return
	}
	item, err := h.service.GetWorkItem(r.Context(), requestActor(r), repoID, number)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) patchWorkItem(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	number, ok := workItemNumberFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrWorkItemNotFound)
		return
	}
	var req service.PatchWorkItemInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	item, err := h.service.PatchWorkItem(r.Context(), requestActor(r), repoID, number, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) closeWorkItem(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	number, ok := workItemNumberFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrWorkItemNotFound)
		return
	}
	item, err := h.service.CloseWorkItem(r.Context(), requestActor(r), repoID, number, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) reopenWorkItem(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	number, ok := workItemNumberFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrWorkItemNotFound)
		return
	}
	item, err := h.service.ReopenWorkItem(r.Context(), requestActor(r), repoID, number, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) listWorkItemComments(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	number, ok := workItemNumberFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrWorkItemNotFound)
		return
	}
	comments, err := h.service.ListWorkItemComments(r.Context(), requestActor(r), repoID, number)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if comments == nil {
		comments = []model.WorkItemComment{}
	}
	writeJSON(w, http.StatusOK, commentsResponse{Comments: comments})
}

func (h *Handler) addWorkItemComment(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	number, ok := workItemNumberFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrWorkItemNotFound)
		return
	}
	var req service.AddCommentInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	comment, err := h.service.AddWorkItemComment(r.Context(), requestActor(r), repoID, number, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, comment)
}

func (h *Handler) addWorkItemRelation(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	number, ok := workItemNumberFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrWorkItemNotFound)
		return
	}
	var req service.AddRelationInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	relation, err := h.service.AddWorkItemRelation(r.Context(), requestActor(r), repoID, number, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, relation)
}

func (h *Handler) removeWorkItemRelation(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	number, ok := workItemNumberFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrWorkItemNotFound)
		return
	}
	targetNumber, err := strconv.Atoi(r.PathValue("target"))
	if err != nil || targetNumber <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_relation", "target number must be positive")
		return
	}
	relation, err := h.service.RemoveWorkItemRelation(r.Context(), requestActor(r), repoID, number, r.PathValue("type"), targetNumber, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, relation)
}

func (h *Handler) getWorkItemLinkedPaths(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	number, ok := workItemNumberFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrWorkItemNotFound)
		return
	}
	result, err := h.service.GetWorkItemLinkedPaths(r.Context(), requestActor(r), repoID, number)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) putWorkItemLinkedPaths(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	number, ok := workItemNumberFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrWorkItemNotFound)
		return
	}
	var req service.SetLinkedPathsInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := h.service.SetWorkItemLinkedPaths(r.Context(), requestActor(r), repoID, number, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
