package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/recordpkg"
	"parametron/internal/pdm/store"
)

// RecordListResult is the deterministic normalized record list response.
type RecordListResult struct {
	Records []model.NormalizedRecord `json:"records"`
	Total   int                      `json:"total"`
	Limit   int                      `json:"limit"`
	Offset  int                      `json:"offset"`
}

// RecordPackageListResult is the deterministic record package list response.
type RecordPackageListResult struct {
	Packages []model.RecordPackage `json:"packages"`
	Total    int                   `json:"total"`
	Limit    int                   `json:"limit"`
	Offset   int                   `json:"offset"`
}

func recordPackageInvalidError(err *recordpkg.Error) error {
	details := map[string]any{"code": err.Code, "message": err.Message}
	if err.Path != "" {
		details["path"] = err.Path
	}
	return model.NewErrorWithDetails("record_package_invalid", "record package rejected: "+err.Message, details)
}

func (s *Service) rejectRecordPackage(
	ctx context.Context,
	job model.Job,
	runnerID int64,
	pkgErr *recordpkg.Error,
	meta RequestMeta,
	now time.Time,
) error {
	origin := audit.OriginRunner
	if meta.Origin != "" {
		origin = meta.Origin
	}
	_ = s.store.RecordAuditEvent(ctx, audit.Event{
		Action:          "record_package.rejected",
		ActorCredential: fmt.Sprintf("runner:%d", runnerID),
		ScopeType:       audit.ScopeRepo,
		ScopeID:         audit.Ptr(job.RepoID),
		Origin:          origin,
		IPAddress:       meta.IPAddress,
		Metadata: map[string]any{
			"jobId":     job.ID,
			"commitSha": job.CommitSHA,
			"code":      pkgErr.Code,
			"path":      pkgErr.Path,
			"message":   pkgErr.Message,
		},
		CreatedAt: now,
	})
	return recordPackageInvalidError(pkgErr)
}

func (s *Service) validateRecordPackageUpload(ctx context.Context, job model.Job, runnerID int64, upload *model.RecordPackageUpload, meta RequestMeta, now time.Time) (*recordpkg.Package, error) {
	if upload == nil {
		return nil, nil
	}
	manifestPath := strings.TrimSpace(upload.Manifest.ContractPath)
	if manifestPath == "" {
		manifestPath = "prm.record-package.json"
	}
	if manifestPath != "prm.record-package.json" {
		return nil, s.rejectRecordPackage(ctx, job, runnerID, &recordpkg.Error{Code: "invalid_manifest_path", Path: manifestPath, Message: "manifest descriptor contract_path must be prm.record-package.json"}, meta, now)
	}
	manifestRef := model.RecordPackageFileRef{
		ContractPath: manifestPath,
		SHA256:       strings.TrimSpace(upload.Manifest.SHA256),
		SizeBytes:    upload.Manifest.SizeBytes,
	}
	if manifestRef.SHA256 == "" {
		return nil, s.rejectRecordPackage(ctx, job, runnerID, &recordpkg.Error{Code: "invalid_sha256", Path: manifestPath, Message: "manifest sha256 is required"}, meta, now)
	}
	descriptors := make([]recordpkg.FileInfo, 0, len(upload.Files)+1)
	descriptors = append(descriptors, recordpkg.FileInfo{ContractPath: manifestRef.ContractPath, SHA256: manifestRef.SHA256, SizeBytes: manifestRef.SizeBytes})
	for _, file := range upload.Files {
		path := strings.TrimSpace(file.ContractPath)
		if path == manifestPath {
			return nil, s.rejectRecordPackage(ctx, job, runnerID, &recordpkg.Error{Code: "duplicate_contract_path", Path: path, Message: "manifest must not be listed in package files"}, meta, now)
		}
		descriptors = append(descriptors, recordpkg.FileInfo{ContractPath: path, SHA256: strings.TrimSpace(file.SHA256), SizeBytes: file.SizeBytes})
	}
	// Basic descriptor validation before touching object storage.
	seen := map[string]struct{}{}
	for _, descriptor := range descriptors {
		if descriptor.ContractPath == "" || descriptor.SizeBytes < 0 || len(descriptor.SHA256) != 64 {
			return nil, s.rejectRecordPackage(ctx, job, runnerID, &recordpkg.Error{Code: "invalid_package_file", Path: descriptor.ContractPath, Message: "package file descriptor is invalid"}, meta, now)
		}
		if _, duplicate := seen[descriptor.ContractPath]; duplicate {
			return nil, s.rejectRecordPackage(ctx, job, runnerID, &recordpkg.Error{Code: "duplicate_contract_path", Path: descriptor.ContractPath, Message: "duplicate package file descriptor"}, meta, now)
		}
		seen[descriptor.ContractPath] = struct{}{}
		info, statErr := s.objects.Stat(ctx, descriptor.SHA256)
		if statErr != nil {
			if errors.Is(statErr, objstore.ErrObjectNotFound) {
				return nil, s.rejectRecordPackage(ctx, job, runnerID, &recordpkg.Error{Code: "object_missing", Path: descriptor.ContractPath, Message: "package file object is missing from object storage"}, meta, now)
			}
			return nil, model.NewError("storage_failed", "package object stat failed")
		}
		if info.SizeBytes != descriptor.SizeBytes {
			return nil, s.rejectRecordPackage(ctx, job, runnerID, &recordpkg.Error{Code: "object_size_mismatch", Path: descriptor.ContractPath, Message: "package file object size does not match descriptor"}, meta, now)
		}
	}
	manifestInfo, statErr := s.objects.Stat(ctx, manifestRef.SHA256)
	if statErr != nil {
		return nil, s.rejectRecordPackage(ctx, job, runnerID, &recordpkg.Error{Code: "object_missing", Path: manifestPath, Message: "manifest object is missing from object storage"}, meta, now)
	}
	if manifestInfo.SizeBytes != manifestRef.SizeBytes {
		return nil, s.rejectRecordPackage(ctx, job, runnerID, &recordpkg.Error{Code: "object_size_mismatch", Path: manifestPath, Message: "manifest object size does not match descriptor"}, meta, now)
	}
	manifestData, err := s.objects.Read(ctx, manifestRef.SHA256)
	if err != nil {
		return nil, model.NewError("storage_failed", "read package manifest failed")
	}
	if int64(len(manifestData)) != manifestRef.SizeBytes {
		return nil, s.rejectRecordPackage(ctx, job, runnerID, &recordpkg.Error{Code: "object_size_mismatch", Path: manifestPath, Message: "manifest object size does not match descriptor"}, meta, now)
	}
	recordPaths, manifestErr := recordpkg.ManifestRecordPaths(manifestData)
	if manifestErr != nil {
		return nil, s.rejectRecordPackage(ctx, job, runnerID, manifestErr, meta, now)
	}
	recordPathSet := map[string]struct{}{}
	for _, path := range recordPaths {
		recordPathSet[strings.TrimSpace(path)] = struct{}{}
	}
	contents := map[string][]byte{"prm.record-package.json": manifestData}
	descriptorByPath := map[string]recordpkg.FileInfo{}
	for _, descriptor := range descriptors {
		descriptorByPath[descriptor.ContractPath] = descriptor
	}
	for path := range recordPathSet {
		descriptor, ok := descriptorByPath[path]
		if !ok {
			continue // recordpkg validation reports missing_package_file deterministically
		}
		content, readErr := s.objects.Read(ctx, descriptor.SHA256)
		if readErr != nil {
			return nil, model.NewError("storage_failed", "read package record failed")
		}
		contents[path] = content
	}
	validated, validationErr := recordpkg.Validate(manifestData, descriptors, contents)
	if validationErr != nil {
		return nil, s.rejectRecordPackage(ctx, job, runnerID, validationErr, meta, now)
	}
	validated.ManifestSHA256 = manifestRef.SHA256
	return &validated, nil
}

func (s *Service) attachRecordLinks(ctx context.Context, records []model.NormalizedRecord, now time.Time) error {
	if len(records) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	linksByRecord, err := s.store.ListRecordArtifactLinks(ctx, ids)
	if err != nil {
		return model.NewError("storage_failed", "load record artifact links failed")
	}
	for i := range records {
		links := linksByRecord[records[i].ID]
		if links == nil {
			records[i].ArtifactLinks = []model.RecordArtifactLink{}
			continue
		}
		for j := range links {
			links[j].DownloadURL = s.presignedGetURL(links[j].SHA256, now)
		}
		records[i].ArtifactLinks = links
	}
	return nil
}

func normalizeRecordPage(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

// ListRecords lists normalized records for one repository with deterministic
// package/manifest ordering, filters, pagination, artifact links, and RBAC.
func (s *Service) ListRecords(ctx context.Context, actor model.User, repoID int64, filter store.RecordQueryFilter) (RecordListResult, error) {
	repo, _, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return RecordListResult{}, err
	}
	if !decision.allows(PermissionRepoRead) {
		return RecordListResult{}, model.ErrForbidden
	}
	filter.ProjectID = repo.ProjectID
	filter.RepoIDs = []int64{repo.ID}
	limit, offset := normalizeRecordPage(filter.Limit, filter.Offset)
	filter.Limit, filter.Offset = limit, offset
	records, total, err := s.store.ListRecords(ctx, filter)
	if err != nil {
		return RecordListResult{}, model.NewError("storage_failed", "list normalized records failed")
	}
	if err := s.attachRecordLinks(ctx, records, time.Now().UTC()); err != nil {
		return RecordListResult{}, err
	}
	if records == nil {
		records = []model.NormalizedRecord{}
	}
	return RecordListResult{Records: records, Total: total, Limit: limit, Offset: offset}, nil
}

// ListProjectRecords lists normalized records across visible repositories of a
// project.
func (s *Service) ListProjectRecords(ctx context.Context, actor model.User, projectSlug string, filter store.RecordQueryFilter) (RecordListResult, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return RecordListResult{}, err
	}
	if !access.Visible {
		return RecordListResult{}, model.ErrForbidden
	}
	repositories, err := s.store.ListRepositories(ctx, projectSlug)
	if err != nil {
		return RecordListResult{}, model.NewError("storage_failed", "list project repositories failed")
	}
	visibleRepoIDs := make([]int64, 0, len(repositories))
	for _, repo := range repositories {
		decision, err := s.evaluateRepoAccessWithAccess(ctx, actor, repo, access)
		if err != nil {
			return RecordListResult{}, err
		}
		if decision.Visible && decision.ReadAllowed {
			visibleRepoIDs = append(visibleRepoIDs, repo.ID)
		}
	}
	requestedRepoID := int64(0)
	if len(filter.RepoIDs) == 1 {
		requestedRepoID = filter.RepoIDs[0]
	}
	limit, offset := normalizeRecordPage(filter.Limit, filter.Offset)
	filter.ProjectID = project.ID
	filter.Limit, filter.Offset = limit, offset
	if len(visibleRepoIDs) == 0 {
		return RecordListResult{Records: []model.NormalizedRecord{}, Total: 0, Limit: limit, Offset: offset}, nil
	}
	if requestedRepoID > 0 {
		visibleSet := map[int64]struct{}{}
		for _, id := range visibleRepoIDs {
			visibleSet[id] = struct{}{}
		}
		if _, ok := visibleSet[requestedRepoID]; !ok {
			return RecordListResult{Records: []model.NormalizedRecord{}, Total: 0, Limit: limit, Offset: offset}, nil
		}
		filter.RepoIDs = []int64{requestedRepoID}
	} else {
		filter.RepoIDs = visibleRepoIDs
	}
	records, total, err := s.store.ListRecords(ctx, filter)
	if err != nil {
		return RecordListResult{}, model.NewError("storage_failed", "list project normalized records failed")
	}
	if err := s.attachRecordLinks(ctx, records, time.Now().UTC()); err != nil {
		return RecordListResult{}, err
	}
	if records == nil {
		records = []model.NormalizedRecord{}
	}
	return RecordListResult{Records: records, Total: total, Limit: limit, Offset: offset}, nil
}

// GetRecord loads one normalized record detail with artifact links.
func (s *Service) GetRecord(ctx context.Context, actor model.User, repoID, recordID int64) (model.NormalizedRecord, error) {
	repo, _, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return model.NormalizedRecord{}, err
	}
	if !decision.allows(PermissionRepoRead) {
		return model.NormalizedRecord{}, model.ErrForbidden
	}
	record, err := s.store.GetNormalizedRecord(ctx, repo.ID, recordID)
	if err != nil {
		if model.Code(err) == "record_not_found" {
			return model.NormalizedRecord{}, model.ErrRecordNotFound
		}
		return model.NormalizedRecord{}, model.NewError("storage_failed", "load normalized record failed")
	}
	records := []model.NormalizedRecord{record}
	if err := s.attachRecordLinks(ctx, records, time.Now().UTC()); err != nil {
		return model.NormalizedRecord{}, err
	}
	return records[0], nil
}

// ListRecordPackages lists accepted packages for one repository.
func (s *Service) ListRecordPackages(ctx context.Context, actor model.User, repoID int64, filter store.RecordPackageListFilter) (RecordPackageListResult, error) {
	repo, _, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return RecordPackageListResult{}, err
	}
	if !decision.allows(PermissionRepoRead) {
		return RecordPackageListResult{}, model.ErrForbidden
	}
	filter.ProjectID = repo.ProjectID
	filter.RepoIDs = []int64{repo.ID}
	limit, offset := normalizeRecordPage(filter.Limit, filter.Offset)
	filter.Limit, filter.Offset = limit, offset
	packages, total, err := s.store.ListRecordPackages(ctx, filter)
	if err != nil {
		return RecordPackageListResult{}, model.NewError("storage_failed", "list record packages failed")
	}
	if packages == nil {
		packages = []model.RecordPackage{}
	}
	return RecordPackageListResult{Packages: packages, Total: total, Limit: limit, Offset: offset}, nil
}

func (s *Service) hydrateRecordPackage(ctx context.Context, pkg model.RecordPackage, now time.Time) (model.RecordPackage, error) {
	records, err := s.store.ListPackageRecords(ctx, pkg.ID)
	if err != nil {
		return model.RecordPackage{}, model.NewError("storage_failed", "load package records failed")
	}
	if err := s.attachRecordLinks(ctx, records, now); err != nil {
		return model.RecordPackage{}, err
	}
	pkg.Records = records
	rawEvidence, err := s.store.ListRecordPackageRawEvidence(ctx, pkg.ID)
	if err != nil {
		return model.RecordPackage{}, model.NewError("storage_failed", "load package raw evidence failed")
	}
	for i := range rawEvidence {
		rawEvidence[i].DownloadURL = s.presignedGetURL(rawEvidence[i].SHA256, now)
	}
	pkg.RawEvidence = rawEvidence
	artifactFiles, err := s.store.ListRecordPackageArtifactFiles(ctx, pkg.ID)
	if err != nil {
		return model.RecordPackage{}, model.NewError("storage_failed", "load package artifact files failed")
	}
	for i := range artifactFiles {
		artifactFiles[i].DownloadURL = s.presignedGetURL(artifactFiles[i].SHA256, now)
	}
	pkg.ArtifactFiles = artifactFiles
	return pkg, nil
}

// GetRecordPackage loads one accepted package with records, raw evidence, and
// artifact file links.
func (s *Service) GetRecordPackage(ctx context.Context, actor model.User, repoID, packageID int64) (model.RecordPackage, error) {
	repo, _, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return model.RecordPackage{}, err
	}
	if !decision.allows(PermissionRepoRead) {
		return model.RecordPackage{}, model.ErrForbidden
	}
	pkg, err := s.store.GetRecordPackageByID(ctx, repo.ID, packageID)
	if err != nil {
		if model.Code(err) == "record_package_not_found" {
			return model.RecordPackage{}, model.ErrRecordPackageNotFound
		}
		return model.RecordPackage{}, model.NewError("storage_failed", "load record package failed")
	}
	return s.hydrateRecordPackage(ctx, pkg, time.Now().UTC())
}

// GetJobRecordPackage loads the accepted package for one job.
func (s *Service) GetJobRecordPackage(ctx context.Context, actor model.User, jobID int64) (model.RecordPackage, error) {
	job, err := s.store.GetJob(ctx, jobID)
	if err != nil {
		return model.RecordPackage{}, err
	}
	repo, err := s.store.GetRepositoryByID(ctx, job.RepoID)
	if err != nil {
		return model.RecordPackage{}, model.NewError("storage_failed", "load job repository failed")
	}
	decision, err := s.repoAccessDecisionForRepo(ctx, actor, repo)
	if err != nil {
		return model.RecordPackage{}, err
	}
	if !decision.allows(PermissionRepoRead) {
		return model.RecordPackage{}, model.ErrForbidden
	}
	pkg, err := s.store.GetRecordPackageByJob(ctx, job.ID)
	if err != nil {
		if model.Code(err) == "record_package_not_found" {
			return model.RecordPackage{}, model.ErrRecordPackageNotFound
		}
		return model.RecordPackage{}, model.NewError("storage_failed", "load job record package failed")
	}
	return s.hydrateRecordPackage(ctx, pkg, time.Now().UTC())
}
