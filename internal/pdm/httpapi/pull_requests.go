package httpapi

import (
	"net/http"
	"strconv"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

type reviewsResponse struct {
	Reviews []model.WorkItemReview `json:"reviews"`
}

func (h *Handler) listPullRequests(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	items, err := h.service.ListPullRequests(r.Context(), requestActor(r), repoID, r.URL.Query().Get("state"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if items == nil {
		items = []model.WorkItem{}
	}
	writeJSON(w, http.StatusOK, workItemsResponse{WorkItems: items})
}

func (h *Handler) createPullRequest(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	var req service.CreatePullRequestInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	item, err := h.service.CreatePullRequest(r.Context(), requestActor(r), repoID, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/repos/"+strconv.FormatInt(repoID, 10)+"/pull-requests/"+strconv.Itoa(item.Number))
	writeJSON(w, http.StatusCreated, item)
}

func (h *Handler) getPullRequest(w http.ResponseWriter, r *http.Request) {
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
	item, err := h.service.GetPullRequest(r.Context(), requestActor(r), repoID, number)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) getPullRequestDiff(w http.ResponseWriter, r *http.Request) {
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
	if err := rejectUnknownQuery(r, map[string]bool{"path": true, "limit": true, "offset": true}); err != nil {
		writeServiceError(w, err)
		return
	}
	limit, err := parseNonNegativeIntQuery(r, "limit")
	if err != nil {
		writeServiceError(w, err)
		return
	}
	offset, err := parseNonNegativeIntQuery(r, "offset")
	if err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.GetPullRequestDiff(r.Context(), requestActor(r), repoID, number, service.PullRequestDiffQuery{
		Path: r.URL.Query().Get("path"), Limit: limit, Offset: offset,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) listPullRequestReviews(w http.ResponseWriter, r *http.Request) {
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
	reviews, err := h.service.ListPullRequestReviews(r.Context(), requestActor(r), repoID, number)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	if reviews == nil {
		reviews = []model.WorkItemReview{}
	}
	writeJSON(w, http.StatusOK, reviewsResponse{Reviews: reviews})
}

func (h *Handler) addPullRequestReview(w http.ResponseWriter, r *http.Request) {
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
	var req service.AddPullRequestReviewInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	review, err := h.service.AddPullRequestReview(r.Context(), requestActor(r), repoID, number, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, review)
}

func (h *Handler) requestPullRequestReview(w http.ResponseWriter, r *http.Request) {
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
	result, err := h.service.RequestPullRequestReview(r.Context(), requestActor(r), repoID, number, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) releasePullRequest(w http.ResponseWriter, r *http.Request) {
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
	var req service.ReleasePullRequestInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	item, err := h.service.ReleasePullRequest(r.Context(), requestActor(r), repoID, number, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}
