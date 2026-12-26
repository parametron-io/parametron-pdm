package httpapi

import (
	"net/http"
	"strconv"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func attachmentIDFromRequest(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func (h *Handler) listWorkItemAttachments(w http.ResponseWriter, r *http.Request) {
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
	query := r.URL.Query()
	allowed := map[string]bool{"path": true, "content_type": true, "sha256": true}
	for key := range query {
		if !allowed[key] {
			writeError(w, http.StatusBadRequest, "invalid_request", "unknown attachment query parameter: "+key)
			return
		}
	}
	result, err := h.service.ListWorkItemAttachments(r.Context(), requestActor(r), repoID, number, service.WorkItemAttachmentListFilter{
		Path: query.Get("path"), ContentType: query.Get("content_type"), SHA256: query.Get("sha256"),
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) createWorkItemAttachmentUploadTarget(w http.ResponseWriter, r *http.Request) {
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
	var req service.AddWorkItemAttachmentInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	target, err := h.service.CreateWorkItemAttachmentUploadTarget(r.Context(), requestActor(r), repoID, number, req)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, target)
}

func (h *Handler) createWorkItemAttachment(w http.ResponseWriter, r *http.Request) {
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
	var req service.AddWorkItemAttachmentInput
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	attachment, err := h.service.CreateWorkItemAttachment(r.Context(), requestActor(r), repoID, number, req, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	w.Header().Set("Location", "/api/v1/repos/"+strconv.FormatInt(repoID, 10)+"/work-items/"+strconv.Itoa(number)+"/attachments/"+strconv.FormatInt(attachment.ID, 10))
	writeJSON(w, http.StatusCreated, attachment)
}

func (h *Handler) getWorkItemAttachment(w http.ResponseWriter, r *http.Request) {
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
	attachmentID, ok := attachmentIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrAttachmentNotFound)
		return
	}
	attachment, err := h.service.GetWorkItemAttachment(r.Context(), requestActor(r), repoID, number, attachmentID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, attachment)
}

func (h *Handler) getWorkItemAttachmentDownloadTarget(w http.ResponseWriter, r *http.Request) {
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
	attachmentID, ok := attachmentIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrAttachmentNotFound)
		return
	}
	target, err := h.service.CreateWorkItemAttachmentDownloadTarget(r.Context(), requestActor(r), repoID, number, attachmentID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, target)
}

func (h *Handler) deleteWorkItemAttachment(w http.ResponseWriter, r *http.Request) {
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
	attachmentID, ok := attachmentIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrAttachmentNotFound)
		return
	}
	deleted, err := h.service.DeleteWorkItemAttachment(r.Context(), requestActor(r), repoID, number, attachmentID, requestMeta(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deleted)
}
