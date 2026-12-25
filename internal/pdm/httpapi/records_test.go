package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func storeObjectBytes(t *testing.T, env testEnv, content []byte) string {
	t.Helper()
	digest := shaHexHTTP(content)
	if _, err := env.objects.Put(context.Background(), digest, bytes.NewReader(content)); err != nil {
		t.Fatalf("store object %s: %v", digest, err)
	}
	return digest
}

func buildHTTPRecordPackageUpload(t *testing.T, env testEnv, artifactContent []byte) (*model.RecordPackageUpload, []byte) {
	t.Helper()
	artifactSHA := storeObjectBytes(t, env, artifactContent)
	execID := strings.Repeat("1", 64)
	artifactID := strings.Repeat("2", 64)
	makeRecord := func(family, recordKey, identityID string, extra map[string]any) []byte {
		payload := map[string]any{
			"family": family, "version": "1.0", "recordKey": recordKey,
			"identity": map[string]any{"ID": identityID, "Algorithm": "sha256-canonical-json-v1", "Family": family, "Version": "1.0"},
			"provenance": map[string]any{
				"SourceRevision": map[string]any{"RevisionID": "rev-http"},
				"Plan":           map[string]any{"PlanID": "plan-http", "PlanHash": "hash-http"},
				"Inputs":         []any{map[string]any{"Kind": "dsl", "Identity": "model-http"}},
			},
		}
		for k, v := range extra {
			payload[k] = v
		}
		data, _ := json.Marshal(payload)
		return append(data, '\n')
	}
	artifactRecordPath := "records/artifacts/" + artifactID + "/prm.artifact-record.json"
	artifactFileContract := "artifacts/files/products/Box/Box.step"
	manifest := map[string]any{
		"schemaVersion": "1.0", "packageKey": "engine-run:plan-http", "layoutVersion": "1.0",
		"ownership": map[string]any{
			"producer": "engine", "localOutputEmitter": "engine",
			"ingestionTarget": "pdm-server", "durableStorageOwner": "pdm-server",
		},
		"records": []map[string]any{
			{"family": "execution", "contractPath": "records/prm.execution-record.json", "recordKey": "exec-http", "identityId": execID},
			{"family": "artifact", "contractPath": artifactRecordPath, "recordKey": "art-http", "identityId": artifactID},
		},
		"artifacts":   []map[string]any{{"contractPath": artifactFileContract}},
		"rawEvidence": []map[string]any{{"contractPath": "raw/prm.report.json"}},
	}
	manifestData, _ := json.MarshalIndent(manifest, "", "  ")
	manifestData = append(manifestData, '\n')
	makeRef := func(content []byte) model.RecordPackageFileRef {
		return model.RecordPackageFileRef{SHA256: storeObjectBytes(t, env, content), SizeBytes: int64(len(content))}
	}
	upload := &model.RecordPackageUpload{}
	upload.Manifest = makeRef(manifestData)
	upload.Manifest.ContractPath = "prm.record-package.json"
	files := map[string][]byte{
		"records/prm.execution-record.json": makeRecord("execution", "exec-http", execID, map[string]any{
			"execution": map[string]any{"outcome": "succeeded"}, "jobs": []any{}, "relatedRecords": map[string]any{},
		}),
		artifactRecordPath: makeRecord("artifact", "art-http", artifactID, map[string]any{
			"artifact": map[string]any{
				"class": "verified_artifact", "type": "step", "path": "products/Box/Box.step",
				"filename": "Box.step", "checksumSha256": artifactSHA,
			},
		}),
		"raw/prm.report.json": []byte(`{"schemaVersion":"1.0","status":"success"}`),
		artifactFileContract:  artifactContent,
	}
	for _, path := range []string{
		"records/prm.execution-record.json", artifactRecordPath, "raw/prm.report.json", artifactFileContract,
	} {
		ref := makeRef(files[path])
		ref.ContractPath = path
		upload.Files = append(upload.Files, ref)
	}
	return upload, []byte(artifactSHA)
}

func TestRecordPackageAndRecordQueryHTTPAPIs(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	commit := seedHTTPMainCommit(t, env, repoID, "prm.project.json", "records-http-seed", []byte(`{"version":"1.0"}`))

	runner, err := env.service.RegisterRunner(ctx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-http-records", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		LicenseSlots: 1, Scope: "global",
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	job, err := env.service.CreateJob(ctx, env.user, repoID, service.CreateJobInput{
		CommitSHA: commit, RequiredEngineVersion: "dev", RequiredAdapters: []string{"freecad"},
	}, service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	picked, err := env.service.PickJob(ctx, runner.ID, "runner-token", service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"})
	if err != nil || picked.Job == nil || picked.Job.ID != job.ID {
		t.Fatalf("PickJob = %+v err=%v", picked, err)
	}
	artifactContent := []byte("STEP-DATA\n")
	upload, _ := buildHTTPRecordPackageUpload(t, env, artifactContent)
	rec := env.request(t, http.MethodPost, "/api/v1/runner/jobs/"+strconv.FormatInt(job.ID, 10)+"/complete", picked.Job.JobToken, map[string]any{
		"status": "passed", "exit_code": 0,
		"artifacts": []map[string]any{{
			"name": "products/Box/Box.step", "content_type": "model/step",
			"size_bytes": len(artifactContent), "sha256": shaHexHTTP(artifactContent),
		}},
		"record_package": upload,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("complete with record package status=%d body=%s", rec.Code, rec.Body.String())
	}
	var completed model.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &completed); err != nil ||
		completed.Status != model.JobPassed || completed.RecordPackageID == nil {
		t.Fatalf("completed job = %+v err=%v", completed, err)
	}
	packageID := *completed.RecordPackageID

	// Job query exposes record package id and package endpoint.
	rec = env.request(t, http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(job.ID, 10), env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get job status=%d", rec.Code)
	}
	var jobBody model.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &jobBody); err != nil || jobBody.RecordPackageID == nil || *jobBody.RecordPackageID != packageID {
		t.Fatalf("job body = %+v err=%v", jobBody, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/jobs/"+strconv.FormatInt(job.ID, 10)+"/record-package", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get job record package status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pkg model.RecordPackage
	if err := json.Unmarshal(rec.Body.Bytes(), &pkg); err != nil || pkg.ID != packageID || len(pkg.Records) != 2 ||
		len(pkg.RawEvidence) != 1 || pkg.RawEvidence[0].DownloadURL == "" || len(pkg.ArtifactFiles) != 1 {
		t.Fatalf("job record package = %+v err=%v", pkg, err)
	}
	if len(pkg.Records[1].ArtifactLinks) != 1 || pkg.Records[1].ArtifactLinks[0].DownloadURL == "" {
		t.Fatalf("artifact links = %+v", pkg.Records[1].ArtifactLinks)
	}

	// Repository record query with filters/pagination and deterministic order.
	rec = env.request(t, http.MethodGet, repoPath+"/records?family=execution&plan_hash=hash-http&limit=1&offset=0", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list repo records status=%d body=%s", rec.Code, rec.Body.String())
	}
	var recordList service.RecordListResult
	if err := json.Unmarshal(rec.Body.Bytes(), &recordList); err != nil || recordList.Total != 1 || len(recordList.Records) != 1 ||
		recordList.Records[0].Family != "execution" || recordList.Records[0].Payload == nil {
		t.Fatalf("record list = %+v err=%v", recordList, err)
	}
	recordID := recordList.Records[0].ID
	rec = env.request(t, http.MethodGet, repoPath+"/records/"+strconv.FormatInt(recordID, 10), env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get record status=%d", rec.Code)
	}
	var record model.NormalizedRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &record); err != nil || record.ID != recordID || record.Payload == nil || record.PlanHash != "hash-http" {
		t.Fatalf("record detail = %+v err=%v", record, err)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/records?family=not-a-family", env.token, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid family status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/records?limit=0", env.token, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid limit status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/records/99999", env.token, nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "record_not_found" {
		t.Fatalf("missing record status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Repository package list/detail and project-scoped record list.
	rec = env.request(t, http.MethodGet, repoPath+"/record-packages?job_id="+strconv.FormatInt(job.ID, 10), env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list packages status=%d body=%s", rec.Code, rec.Body.String())
	}
	var packageList service.RecordPackageListResult
	if err := json.Unmarshal(rec.Body.Bytes(), &packageList); err != nil || packageList.Total != 1 || len(packageList.Packages) != 1 || packageList.Packages[0].ID != packageID {
		t.Fatalf("package list = %+v err=%v", packageList, err)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/record-packages/"+strconv.FormatInt(packageID, 10), env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get package status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/record-packages/99999", env.token, nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "record_package_not_found" {
		t.Fatalf("missing package status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-a/records?repo_id="+strconv.FormatInt(repoID, 10), env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("project records status=%d body=%s", rec.Code, rec.Body.String())
	}
	var projectRecords service.RecordListResult
	if err := json.Unmarshal(rec.Body.Bytes(), &projectRecords); err != nil || projectRecords.Total != 2 || len(projectRecords.Records) != 2 {
		t.Fatalf("project records = %+v err=%v", projectRecords, err)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/records", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized records status=%d, want 401", rec.Code)
	}
}
