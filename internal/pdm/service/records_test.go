package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

type ingestPackageFixture struct {
	upload          *model.RecordPackageUpload
	manifest        []byte
	artifactContent []byte
	artifactSHA     string
	recordIDs       map[string]string
}

func uploadPackageObject(t *testing.T, fx fixture, content []byte) model.RecordPackageFileRef {
	t.Helper()
	digest := uploadObject(t, fx, content)
	return model.RecordPackageFileRef{SHA256: digest, SizeBytes: int64(len(content))}
}

func buildRecordPayload(t *testing.T, family, recordKey, identityID string, extra map[string]any) []byte {
	t.Helper()
	payload := map[string]any{
		"family":    family,
		"version":   "1.0",
		"recordKey": recordKey,
		"identity": map[string]any{
			"ID": identityID, "Algorithm": "sha256-canonical-json-v1", "Family": family, "Version": "1.0",
		},
		"provenance": map[string]any{
			"SourceRevision": map[string]any{"RevisionID": "rev-1"},
			"Plan":           map[string]any{"PlanID": "plan-1", "PlanHash": "hash-1"},
			"Inputs": []any{
				map[string]any{"Kind": "dsl", "Identity": "model-1"},
				map[string]any{"Kind": "table", "Identity": "table-1"},
			},
		},
	}
	for key, value := range extra {
		payload[key] = value
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal record payload: %v", err)
	}
	return append(data, '\n')
}

func buildIngestPackage(t *testing.T, fx fixture, artifactContent []byte) ingestPackageFixture {
	t.Helper()
	artifactSHA := digestBytes(artifactContent)
	ids := map[string]string{}
	for i := 1; i <= 7; i++ {
		ids[fmt.Sprintf("r%d", i)] = fmt.Sprintf("%064x", i)
	}
	type manifestRecord struct {
		Family       string `json:"family"`
		ContractPath string `json:"contractPath"`
		RecordKey    string `json:"recordKey"`
		IdentityID   string `json:"identityId"`
	}
	type rawEvidenceRef struct {
		ContractPath string `json:"contractPath"`
	}
	recordEntries := []manifestRecord{
		{Family: "execution", ContractPath: "records/prm.execution-record.json", RecordKey: "exec-key", IdentityID: ids["r1"]},
		{Family: "artifact", ContractPath: "records/artifacts/" + ids["r2"] + "/prm.artifact-record.json", RecordKey: "artifact-key", IdentityID: ids["r2"]},
		{Family: "observation", ContractPath: "records/outcomes/out-1/prm.observation-record.json", RecordKey: "obs-key", IdentityID: ids["r3"]},
		{Family: "reference", ContractPath: "records/outcomes/out-1/prm.reference-record.json", RecordKey: "ref-key", IdentityID: ids["r4"]},
		{Family: "verification", ContractPath: "records/outcomes/out-1/prm.verification-record.json", RecordKey: "verify-key", IdentityID: ids["r5"]},
		{Family: "failure", ContractPath: "records/prm.failure-record.json", RecordKey: "failure-key", IdentityID: ids["r6"]},
	}
	recordContents := map[string][]byte{
		"records/prm.execution-record.json": buildRecordPayload(t, "execution", "exec-key", ids["r1"], map[string]any{
			"execution": map[string]any{"outcome": "succeeded"}, "jobs": []any{}, "relatedRecords": map[string]any{},
		}),
		"records/artifacts/" + ids["r2"] + "/prm.artifact-record.json": buildRecordPayload(t, "artifact", "artifact-key", ids["r2"], map[string]any{
			"artifact": map[string]any{
				"class": "verified_artifact", "type": "step", "path": "products/Box/Box.step",
				"filename": "Box.step", "checksumSha256": artifactSHA,
			},
		}),
		"records/outcomes/out-1/prm.observation-record.json": buildRecordPayload(t, "observation", "obs-key", ids["r3"], map[string]any{
			"observation": map[string]any{"facts": []any{map[string]any{"kind": "parameter", "key": "length"}}},
		}),
		"records/outcomes/out-1/prm.reference-record.json": buildRecordPayload(t, "reference", "ref-key", ids["r4"], map[string]any{
			"reference": map[string]any{},
		}),
		"records/outcomes/out-1/prm.verification-record.json": buildRecordPayload(t, "verification", "verify-key", ids["r5"], map[string]any{
			"verification": map[string]any{"outcome": "pass"},
		}),
		"records/prm.failure-record.json": buildRecordPayload(t, "failure", "failure-key", ids["r6"], map[string]any{
			"failure": map[string]any{"class": "runtime", "message": "controlled failure"},
		}),
	}
	rawContents := map[string][]byte{
		"raw/prm.report.json":                        []byte(`{"schemaVersion":"1.0","status":"success"}`),
		"raw/runtime/prm.result.json":                []byte(`{"schemaVersion":"1.0","status":"succeeded"}`),
		"raw/outcomes/out-1/runtime/prm.result.json": []byte(`{"schemaVersion":"1.0","status":"succeeded","outcome":"out-1"}`),
	}
	artifactPath := "artifacts/files/products/Box/Box.step"
	manifest := map[string]any{
		"schemaVersion": "1.0",
		"packageKey":    "engine-run:plan-1",
		"layoutVersion": "1.0",
		"ownership": map[string]any{
			"producer": "engine", "localOutputEmitter": "engine",
			"ingestionTarget": "pdm-server", "durableStorageOwner": "pdm-server",
		},
		"records":   recordEntries,
		"artifacts": []rawEvidenceRef{{ContractPath: artifactPath}},
		"rawEvidence": []rawEvidenceRef{
			{ContractPath: "raw/prm.report.json"},
			{ContractPath: "raw/runtime/prm.result.json"},
			{ContractPath: "raw/outcomes/out-1/runtime/prm.result.json"},
		},
	}
	manifestData, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	manifestData = append(manifestData, '\n')
	upload := &model.RecordPackageUpload{}
	manifestRef := uploadPackageObject(t, fx, manifestData)
	upload.Manifest = model.RecordPackageFileRef{ContractPath: "prm.record-package.json", SHA256: manifestRef.SHA256, SizeBytes: manifestRef.SizeBytes}
	addFile := func(path string, content []byte) {
		ref := uploadPackageObject(t, fx, content)
		ref.ContractPath = path
		upload.Files = append(upload.Files, ref)
	}
	for _, path := range []string{
		"records/prm.execution-record.json",
		"records/artifacts/" + ids["r2"] + "/prm.artifact-record.json",
		"records/outcomes/out-1/prm.observation-record.json",
		"records/outcomes/out-1/prm.reference-record.json",
		"records/outcomes/out-1/prm.verification-record.json",
		"records/prm.failure-record.json",
	} {
		addFile(path, recordContents[path])
	}
	for _, path := range []string{"raw/prm.report.json", "raw/runtime/prm.result.json", "raw/outcomes/out-1/runtime/prm.result.json"} {
		addFile(path, rawContents[path])
	}
	addFile(artifactPath, artifactContent)
	return ingestPackageFixture{
		upload: upload, manifest: manifestData, artifactContent: artifactContent,
		artifactSHA: artifactSHA, recordIDs: ids,
	}
}

func pickRecordJob(t *testing.T, fx fixture, repoID int64, commit string) (model.Job, string) {
	t.Helper()
	runnerName := "runner-records"
	if len(commit) >= 8 {
		runnerName += "-" + commit[:8]
	}
	runner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: runnerName, OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		LicenseSlots: 1, Scope: "global",
	})
	job := createTestJob(t, fx, repoID, service.CreateJobInput{
		CommitSHA: commit, RequiredEngineVersion: "dev", RequiredAdapters: []string{"freecad"},
	})
	picked, err := fx.service.PickJob(context.Background(), runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != job.ID {
		t.Fatalf("PickJob = %+v err=%v", picked, err)
	}
	return job, picked.Job.JobToken
}

func TestRecordPackageIngestionQueryArtifactsAndRawEvidence(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	commit := seedRepoFiles(t, fx, repo.ID, "records-seed", map[string][]byte{"prm.project.json": []byte(`{"version":"1.0"}`)})
	fixture := buildIngestPackage(t, fx, []byte("STEP-DATA\n"))
	job, jobToken := pickRecordJob(t, fx, repo.ID, commit)
	completed, err := fx.service.CompleteRunnerJob(ctx, job.ID, jobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, NormalizedRecord: json.RawMessage(fixture.manifest),
		Artifacts: []service.JobCompletionArtifact{{
			Name: "products/Box/Box.step", ContentType: "model/step",
			SizeBytes: int64(len(fixture.artifactContent)), SHA256: fixture.artifactSHA,
		}},
		RecordPackage: fixture.upload,
	}, apiMeta())
	if err != nil {
		t.Fatalf("CompleteRunnerJob: %v", err)
	}
	if completed.Status != model.JobPassed || completed.RecordPackageID == nil {
		t.Fatalf("completed job = %+v", completed)
	}
	packageID := *completed.RecordPackageID
	jobAfter, err := fx.service.GetJob(ctx, fx.user, job.ID)
	if err != nil || jobAfter.RecordPackageID == nil || *jobAfter.RecordPackageID != packageID {
		t.Fatalf("GetJob record package id = %+v err=%v", jobAfter, err)
	}
	var ingestedAudit, rejectedAudit int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'record_package.ingested'`).Scan(&ingestedAudit); err != nil || ingestedAudit != 1 {
		t.Fatalf("ingested audit = %d err=%v", ingestedAudit, err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'record_package.rejected'`).Scan(&rejectedAudit); err != nil || rejectedAudit != 0 {
		t.Fatalf("rejected audit = %d err=%v", rejectedAudit, err)
	}

	// Package detail preserves manifest/ownership, outcome scopes, raw evidence, and links.
	pkg, err := fx.service.GetJobRecordPackage(ctx, fx.user, job.ID)
	if err != nil {
		t.Fatalf("GetJobRecordPackage: %v", err)
	}
	if pkg.ID != packageID || pkg.PackageKey != "engine-run:plan-1" || pkg.SchemaVersion != "1.0" ||
		pkg.LayoutVersion != "1.0" || pkg.RecordCount != 6 || pkg.RawEvidenceCount != 3 || pkg.ArtifactFileCount != 1 {
		t.Fatalf("unexpected package detail: %+v", pkg)
	}
	if !bytes.Equal(pkg.Manifest, fixture.manifest) {
		t.Fatalf("manifest bytes were not preserved")
	}
	if len(pkg.Records) != 6 || len(pkg.RawEvidence) != 3 || len(pkg.ArtifactFiles) != 1 {
		t.Fatalf("unexpected hydrated package counts: %+v", pkg)
	}
	if pkg.RawEvidence[0].DownloadURL == "" || pkg.ArtifactFiles[0].DownloadURL == "" {
		t.Fatalf("missing raw/artifact download links: %+v %+v", pkg.RawEvidence[0], pkg.ArtifactFiles[0])
	}
	if pkg.RawEvidence[0].OutcomeKey != "out-1" && pkg.RawEvidence[2].OutcomeKey != "out-1" {
		t.Fatalf("raw evidence outcome scopes not preserved: %+v", pkg.RawEvidence)
	}
	artifactRecord := pkg.Records[1]
	if artifactRecord.Family != "artifact" || len(artifactRecord.ArtifactLinks) != 1 ||
		artifactRecord.ArtifactLinks[0].SHA256 != fixture.artifactSHA ||
		artifactRecord.ArtifactLinks[0].Name != "products/Box/Box.step" ||
		artifactRecord.ArtifactLinks[0].DownloadURL == "" {
		t.Fatalf("artifact record links = %+v", artifactRecord.ArtifactLinks)
	}

	// Query filters, deterministic manifest order, and pagination.
	all, err := fx.service.ListRecords(ctx, fx.user, repo.ID, store.RecordQueryFilter{Limit: 50})
	if err != nil || all.Total != 6 || len(all.Records) != 6 {
		t.Fatalf("ListRecords all = %+v err=%v", all, err)
	}
	families := make([]string, len(all.Records))
	for i, record := range all.Records {
		families[i] = record.Family
	}
	if strings.Join(families, ",") != "execution,artifact,observation,reference,verification,failure" {
		t.Fatalf("record order = %v", families)
	}
	if all.Records[0].Sequence != 0 || all.Records[5].Sequence != 5 || all.Records[0].PlanHash != "hash-1" ||
		all.Records[0].SourceRevisionID != "rev-1" || all.Records[0].PayloadSHA256 != digestBytes(all.Records[0].Payload) {
		t.Fatalf("record provenance/identity fields = %+v", all.Records[0])
	}
	page, err := fx.service.ListRecords(ctx, fx.user, repo.ID, store.RecordQueryFilter{Limit: 2, Offset: 2})
	if err != nil || page.Total != 6 || len(page.Records) != 2 || page.Records[0].Family != "observation" || page.Records[1].Family != "reference" {
		t.Fatalf("paged records = %+v err=%v", page, err)
	}
	for _, tc := range []struct {
		filter store.RecordQueryFilter
		want   int
	}{
		{store.RecordQueryFilter{Family: "execution"}, 1},
		{store.RecordQueryFilter{Family: "artifact"}, 1},
		{store.RecordQueryFilter{OutcomeKey: "out-1"}, 3},
		{store.RecordQueryFilter{IdentityID: fixture.recordIDs["r3"]}, 1},
		{store.RecordQueryFilter{RecordKey: "verify-key"}, 1},
		{store.RecordQueryFilter{ContractPath: "records/outcomes/out-1/prm.verification-record.json"}, 1},
		{store.RecordQueryFilter{PlanID: "plan-1", PlanHash: "hash-1"}, 6},
		{store.RecordQueryFilter{SourceRevisionID: "rev-1"}, 6},
		{store.RecordQueryFilter{InputKind: "dsl", InputIdentity: "model-1"}, 6},
		{store.RecordQueryFilter{InputKind: "table", InputIdentity: "table-1"}, 6},
		{store.RecordQueryFilter{VerificationOutcome: "pass"}, 1},
		{store.RecordQueryFilter{FailureClass: "runtime"}, 1},
		{store.RecordQueryFilter{JobID: job.ID, PackageID: packageID, CommitSHA: commit}, 6},
	} {
		result, err := fx.service.ListRecords(ctx, fx.user, repo.ID, tc.filter)
		if err != nil || result.Total != tc.want || len(result.Records) != tc.want {
			t.Fatalf("filter %+v = total %d len %d err=%v, want %d", tc.filter, result.Total, len(result.Records), err, tc.want)
		}
	}
	projectRecords, err := fx.service.ListProjectRecords(ctx, fx.user, "project-a", store.RecordQueryFilter{Limit: 50})
	if err != nil || projectRecords.Total != 6 || len(projectRecords.Records) != 6 {
		t.Fatalf("ListProjectRecords = %+v err=%v", projectRecords, err)
	}
	recordDetail, err := fx.service.GetRecord(ctx, fx.user, repo.ID, all.Records[1].ID)
	if err != nil || recordDetail.ID != all.Records[1].ID || recordDetail.Payload == nil || len(recordDetail.ArtifactLinks) != 1 {
		t.Fatalf("GetRecord = %+v err=%v", recordDetail, err)
	}
	packages, err := fx.service.ListRecordPackages(ctx, fx.user, repo.ID, store.RecordPackageListFilter{JobID: job.ID})
	if err != nil || packages.Total != 1 || len(packages.Packages) != 1 || packages.Packages[0].ID != packageID {
		t.Fatalf("ListRecordPackages = %+v err=%v", packages, err)
	}
	if _, err := fx.service.GetRecord(ctx, fx.user, repo.ID, 999999); model.Code(err) != "record_not_found" {
		t.Fatalf("missing record code = %q", model.Code(err))
	}
	if _, err := fx.service.GetRecordPackage(ctx, fx.user, repo.ID, 999999); model.Code(err) != "record_package_not_found" {
		t.Fatalf("missing package code = %q", model.Code(err))
	}
}

func TestRecordPackageRejectionAuditsAndRetryAcceptsValidPackage(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	commit := seedRepoFiles(t, fx, repo.ID, "records-reject-seed", map[string][]byte{"prm.project.json": []byte(`{"version":"1.0"}`)})
	job, jobToken := pickRecordJob(t, fx, repo.ID, commit)

	// Missing object descriptor rejects deterministically with audit and consumes no package.
	badUpload := &model.RecordPackageUpload{
		Manifest: model.RecordPackageFileRef{ContractPath: "prm.record-package.json", SHA256: strings.Repeat("f", 64), SizeBytes: 10},
	}
	if _, err := fx.service.CompleteRunnerJob(ctx, job.ID, jobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, RecordPackage: badUpload,
	}, apiMeta()); model.Code(err) != "record_package_invalid" {
		t.Fatalf("missing object package code = %q err=%v", model.Code(err), err)
	}
	var details *model.Error
	var rejectedAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'record_package.rejected' ORDER BY id DESC LIMIT 1`).Scan(&rejectedAudit); err != nil {
		t.Fatalf("load rejection audit: %v", err)
	}
	if !strings.Contains(rejectedAudit, `"code":"object_missing"`) {
		t.Fatalf("unexpected rejection audit: %s", rejectedAudit)
	}

	// Unsupported schema version rejects with deterministic reason; job stays running.
	var manifestDoc map[string]any
	validFixture := buildIngestPackage(t, fx, []byte("STEP-DATA\n"))
	_ = json.Unmarshal(validFixture.manifest, &manifestDoc)
	manifestDoc["schemaVersion"] = "9.9"
	badManifest, _ := json.Marshal(manifestDoc)
	badRef := uploadPackageObject(t, fx, badManifest)
	badVersionUpload := &model.RecordPackageUpload{
		Manifest: model.RecordPackageFileRef{ContractPath: "prm.record-package.json", SHA256: badRef.SHA256, SizeBytes: badRef.SizeBytes},
	}
	_, err := fx.service.CompleteRunnerJob(ctx, job.ID, jobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, RecordPackage: badVersionUpload,
	}, apiMeta())
	if model.Code(err) != "record_package_invalid" {
		t.Fatalf("bad schema code = %q err=%v", model.Code(err), err)
	}
	if !errorsAs(err, &details) || details.Details["code"] != "unsupported_schema_version" {
		t.Fatalf("bad schema details = %+v", details)
	}
	running, err := fx.service.GetJob(ctx, fx.user, job.ID)
	if err != nil || running.Status != model.JobRunning {
		t.Fatalf("job after rejection = %+v err=%v", running, err)
	}
	var packagesAfterReject int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_packages`).Scan(&packagesAfterReject); err != nil || packagesAfterReject != 0 {
		t.Fatalf("packages after rejection = %d err=%v", packagesAfterReject, err)
	}

	// The same job token can complete with a valid package after validation-only rejection.
	completed, err := fx.service.CompleteRunnerJob(ctx, job.ID, jobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, NormalizedRecord: json.RawMessage(validFixture.manifest),
		Artifacts: []service.JobCompletionArtifact{{
			Name: "products/Box/Box.step", ContentType: "model/step",
			SizeBytes: int64(len(validFixture.artifactContent)), SHA256: validFixture.artifactSHA,
		}},
		RecordPackage: validFixture.upload,
	}, apiMeta())
	if err != nil || completed.Status != model.JobPassed || completed.RecordPackageID == nil {
		t.Fatalf("valid retry completion = %+v err=%v", completed, err)
	}
	var rejectedCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'record_package.rejected'`).Scan(&rejectedCount); err != nil || rejectedCount != 2 {
		t.Fatalf("rejected audit count = %d err=%v, want 2", rejectedCount, err)
	}
}

func TestRecordPackageVisibilityAndProjectQueryFiltering(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	dave := rbacUser(t, fx, "dave")
	project := ownedProject(t, fx, owner, "records-vis", "private")
	repo, err := fx.service.CreateRepository(ctx, owner, "records-vis", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	assignTeamMembers(t, fx, owner, "records-vis", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, "records-vis", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	_ = project
	commit := seedRepoFile(t, fx, owner, repo.ID, "prm.project.json", "records-vis-seed", []byte(`{"version":"1.0"}`))
	runner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-records-vis", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		LicenseSlots: 1, Scope: "global",
	})
	job := createTestJob(t, fx, repo.ID, service.CreateJobInput{CommitSHA: commit})
	picked, err := fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil {
		t.Fatalf("PickJob = %+v err=%v", picked, err)
	}
	fixture := buildIngestPackage(t, fx, []byte("STEP-DATA\n"))
	if _, err := fx.service.CompleteRunnerJob(ctx, job.ID, picked.Job.JobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, NormalizedRecord: json.RawMessage(fixture.manifest),
		Artifacts: []service.JobCompletionArtifact{{
			Name: "products/Box/Box.step", ContentType: "model/step",
			SizeBytes: int64(len(fixture.artifactContent)), SHA256: fixture.artifactSHA,
		}},
		RecordPackage: fixture.upload,
	}, apiMeta()); err != nil {
		t.Fatalf("CompleteRunnerJob: %v", err)
	}
	// Hidden in-revision repo: product-team bob cannot read records/packages; outsider dave cannot either.
	if err := fx.store.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repo.ID, FieldKey: "status", ValueJSON: `"in-revision"`,
		UpdatedBy: owner.ID, Origin: "api", IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("set in-revision: %v", err)
	}
	if _, err := fx.service.ListRecords(ctx, bob, repo.ID, store.RecordQueryFilter{}); model.Code(err) != "forbidden" {
		t.Fatalf("bob repo records code = %q, want forbidden", model.Code(err))
	}
	bobProject, err := fx.service.ListProjectRecords(ctx, bob, "records-vis", store.RecordQueryFilter{})
	if err != nil || bobProject.Total != 0 || len(bobProject.Records) != 0 {
		t.Fatalf("bob project records = %+v err=%v, want empty", bobProject, err)
	}
	if _, err := fx.service.ListProjectRecords(ctx, dave, "records-vis", store.RecordQueryFilter{}); model.Code(err) != "forbidden" {
		t.Fatalf("dave project records code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ListRecords(ctx, dave, repo.ID, store.RecordQueryFilter{}); model.Code(err) != "forbidden" {
		t.Fatalf("dave repo records code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.GetRecordPackage(ctx, dave, repo.ID, 1); model.Code(err) != "forbidden" {
		t.Fatalf("dave package code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ListRecords(ctx, alice, repo.ID, store.RecordQueryFilter{}); err != nil {
		t.Fatalf("alice (mechanical) records in in-revision should remain visible: %v", err)
	}
	if _, err := fx.service.ListRecords(ctx, owner, repo.ID, store.RecordQueryFilter{}); err != nil {
		t.Fatalf("owner records after hidden: %v", err)
	}
	projectRecords, err := fx.service.ListProjectRecords(ctx, owner, "records-vis", store.RecordQueryFilter{})
	if err != nil || projectRecords.Total != 6 {
		t.Fatalf("owner project records = %+v err=%v", projectRecords, err)
	}
}
