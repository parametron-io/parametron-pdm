package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func parseNonNegativeIntQuery(r *http.Request, key string) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0, model.NewError("invalid_request", key+" must be a non-negative integer")
	}
	return value, nil
}

func parseBoolQuery(r *http.Request, key string) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key)))
	switch raw {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, model.NewError("invalid_request", key+" must be true or false")
	}
}

func rejectUnknownQuery(r *http.Request, allowed map[string]bool) error {
	for key := range r.URL.Query() {
		if !allowed[key] {
			return model.NewError("invalid_request", "unknown query parameter: "+key)
		}
	}
	return nil
}

func (h *Handler) listRepositoryTree(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	if err := rejectUnknownQuery(r, map[string]bool{
		"branch": true, "commit": true, "path": true, "recursive": true, "limit": true, "offset": true,
	}); err != nil {
		writeServiceError(w, err)
		return
	}
	recursive, err := parseBoolQuery(r, "recursive")
	if err != nil {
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
	result, err := h.service.ListRepositoryTree(r.Context(), requestActor(r), repoID, service.RepoTreeQuery{
		Branch: r.URL.Query().Get("branch"), Commit: r.URL.Query().Get("commit"),
		Path: r.URL.Query().Get("path"), Recursive: recursive, Limit: limit, Offset: offset,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getRepositoryFile(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	if err := rejectUnknownQuery(r, map[string]bool{"branch": true, "commit": true}); err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.GetRepositoryFile(r.Context(), requestActor(r), repoID,
		r.URL.Query().Get("branch"), r.URL.Query().Get("commit"), r.PathValue("path"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getRepositoryFileDownloadTarget(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	if err := rejectUnknownQuery(r, map[string]bool{"branch": true, "commit": true, "path": true}); err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.GetRepositoryFileDownloadTarget(r.Context(), requestActor(r), repoID,
		r.URL.Query().Get("branch"), r.URL.Query().Get("commit"), r.URL.Query().Get("path"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) listRepositoryCommits(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	if err := rejectUnknownQuery(r, map[string]bool{"branch": true, "commit": true, "limit": true, "offset": true}); err != nil {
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
	result, err := h.service.ListRepositoryCommits(r.Context(), requestActor(r), repoID,
		r.URL.Query().Get("branch"), r.URL.Query().Get("commit"), limit, offset)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getRepositoryCommit(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	if err := rejectUnknownQuery(r, map[string]bool{}); err != nil {
		writeServiceError(w, err)
		return
	}
	result, err := h.service.GetRepositoryCommit(r.Context(), requestActor(r), repoID, r.PathValue("sha"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) listRepositoryCommitChanges(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	if err := rejectUnknownQuery(r, map[string]bool{"base": true, "path": true, "limit": true, "offset": true}); err != nil {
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
	result, err := h.service.ListRepositoryCommitChanges(r.Context(), requestActor(r), repoID,
		r.PathValue("sha"), r.URL.Query().Get("base"), r.URL.Query().Get("path"), limit, offset)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getRepositoryCommitDiff(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	if err := rejectUnknownQuery(r, map[string]bool{"base": true, "path": true, "limit": true, "offset": true}); err != nil {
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
	result, err := h.service.GetRepositoryCommitDiff(r.Context(), requestActor(r), repoID,
		r.PathValue("sha"), r.URL.Query().Get("base"), r.URL.Query().Get("path"), limit, offset)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) compareRepositoryCommits(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	if err := rejectUnknownQuery(r, map[string]bool{"base": true, "head": true, "path": true, "limit": true, "offset": true}); err != nil {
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
	result, err := h.service.CompareRepositoryCommits(r.Context(), requestActor(r), repoID, service.RepoDiffQuery{
		Base: r.URL.Query().Get("base"), Head: r.URL.Query().Get("head"),
		Path: r.URL.Query().Get("path"), Limit: limit, Offset: offset,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
