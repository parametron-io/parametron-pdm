package httpapi

import (
	"net/http"
	"strconv"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

var recordFamilies = map[string]struct{}{
	"execution": {}, "artifact": {}, "observation": {}, "reference": {}, "failure": {}, "verification": {},
}

func parsePositiveQueryInt(query string, name string) (int64, bool) {
	raw := strings.TrimSpace(query)
	if raw == "" {
		return 0, true
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0, false
	}
	return value, true
}

func parseRecordPage(r *http.Request) (int, int, bool) {
	query := r.URL.Query()
	limit := 0
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value <= 0 || value > 200 {
			return 0, 0, false
		}
		limit = value
	}
	offset := 0
	if raw := strings.TrimSpace(query.Get("offset")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 {
			return 0, 0, false
		}
		offset = value
	}
	return limit, offset, true
}

func parseRecordQueryFilter(r *http.Request) (store.RecordQueryFilter, bool) {
	query := r.URL.Query()
	filter := store.RecordQueryFilter{
		CommitSHA:           strings.TrimSpace(query.Get("commit_sha")),
		Family:              strings.TrimSpace(query.Get("family")),
		OutcomeKey:          strings.TrimSpace(query.Get("outcome_key")),
		RecordKey:           strings.TrimSpace(query.Get("record_key")),
		IdentityID:          strings.TrimSpace(query.Get("identity_id")),
		ContractPath:        strings.TrimSpace(query.Get("contract_path")),
		PlanID:              strings.TrimSpace(query.Get("plan_id")),
		PlanHash:            strings.TrimSpace(query.Get("plan_hash")),
		SourceRevisionID:    strings.TrimSpace(query.Get("source_revision_id")),
		InputKind:           strings.TrimSpace(query.Get("input_kind")),
		InputIdentity:       strings.TrimSpace(query.Get("input_identity")),
		VerificationOutcome: strings.TrimSpace(query.Get("verification_outcome")),
		FailureClass:        strings.TrimSpace(query.Get("failure_class")),
	}
	if filter.Family != "" {
		if _, ok := recordFamilies[filter.Family]; !ok {
			return filter, false
		}
	}
	var ok bool
	if filter.JobID, ok = parsePositiveQueryInt(query.Get("job_id"), "job_id"); !ok {
		return filter, false
	}
	if filter.PackageID, ok = parsePositiveQueryInt(query.Get("package_id"), "package_id"); !ok {
		return filter, false
	}
	if rawRepo := strings.TrimSpace(query.Get("repo_id")); rawRepo != "" {
		repoID, err := strconv.ParseInt(rawRepo, 10, 64)
		if err != nil || repoID <= 0 {
			return filter, false
		}
		filter.RepoIDs = []int64{repoID}
	}
	limit, offset, ok := parseRecordPage(r)
	if !ok {
		return filter, false
	}
	filter.Limit, filter.Offset = limit, offset
	return filter, true
}

func (h *Handler) listRepositoryRecords(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	filter, ok := parseRecordQueryFilter(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid record query filter")
		return
	}
	result, err := h.service.ListRecords(r.Context(), requestActor(r), repoID, filter)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) listProjectRecords(w http.ResponseWriter, r *http.Request) {
	filter, ok := parseRecordQueryFilter(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid record query filter")
		return
	}
	result, err := h.service.ListProjectRecords(r.Context(), requestActor(r), r.PathValue("project"), filter)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getRepositoryRecord(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	recordID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || recordID <= 0 {
		writeServiceError(w, model.ErrRecordNotFound)
		return
	}
	record, err := h.service.GetRecord(r.Context(), requestActor(r), repoID, recordID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, record)
}

func (h *Handler) listRepositoryRecordPackages(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	query := r.URL.Query()
	filter := store.RecordPackageListFilter{
		CommitSHA:  strings.TrimSpace(query.Get("commit_sha")),
		PackageKey: strings.TrimSpace(query.Get("package_key")),
	}
	var valid bool
	if filter.JobID, valid = parsePositiveQueryInt(query.Get("job_id"), "job_id"); !valid {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid record package query filter")
		return
	}
	limit, offset, valid := parseRecordPage(r)
	if !valid {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid record package query filter")
		return
	}
	filter.Limit, filter.Offset = limit, offset
	result, err := h.service.ListRecordPackages(r.Context(), requestActor(r), repoID, filter)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Handler) getRepositoryRecordPackage(w http.ResponseWriter, r *http.Request) {
	repoID, ok := repositoryIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	packageID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || packageID <= 0 {
		writeServiceError(w, model.ErrRecordPackageNotFound)
		return
	}
	pkg, err := h.service.GetRecordPackage(r.Context(), requestActor(r), repoID, packageID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pkg)
}

func (h *Handler) getJobRecordPackage(w http.ResponseWriter, r *http.Request) {
	jobID, ok := jobIDFromRequest(r)
	if !ok {
		writeServiceError(w, model.ErrNotFound)
		return
	}
	pkg, err := h.service.GetJobRecordPackage(r.Context(), requestActor(r), jobID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pkg)
}
