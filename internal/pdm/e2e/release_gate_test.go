package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/runner"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
)

const (
	releaseGateProjectSlug = "release-gate-project"
	releaseGateRepoSlug    = "release-gate-repo"
)

type releaseGateJobSummary struct {
	JobID                     int64             `json:"job_id"`
	Status                    string            `json:"status"`
	ExitCode                  int               `json:"exit_code"`
	DSLHash                   string            `json:"dsl_hash"`
	PlanHash                  string            `json:"plan_hash"`
	ArtifactNames             []string          `json:"artifact_names"`
	RelocationStableChecksums map[string]string `json:"relocation_stable_checksums"`
	RecordPackageID           int64             `json:"record_package_id"`
	PackageKey                string            `json:"package_key"`
	RecordCount               int               `json:"record_count"`
	RawEvidenceCount          int               `json:"raw_evidence_count"`
	ArtifactRecordCount       int               `json:"artifact_record_count"`
	RecordFamilies            []string          `json:"record_families"`
	VerificationOutcome       string            `json:"verification_outcome"`
}

type releaseGateBackupSummary struct {
	BackupDir       string `json:"backup_dir"`
	RestoredDir     string `json:"restored_dir"`
	RestoreAudit    int    `json:"restore_audit"`
	RestoredDBPath  string `json:"restored_db_path"`
	RestoredHeadSHA string `json:"restored_head_sha"`
	RestoredObjects int    `json:"restored_objects"`
}

type releaseGateReport struct {
	SchemaVersion  string                   `json:"schemaVersion"`
	Status         string                   `json:"status"`
	Gate           string                   `json:"gate"`
	EngineBin      string                   `json:"engine_bin"`
	FreecadRuntime string                   `json:"freecad_runtime"`
	PdmBin         string                   `json:"pdm_bin"`
	FixtureDir     string                   `json:"fixture_dir"`
	FixtureSHA256  string                   `json:"fixture_sha256"`
	ProjectSlug    string                   `json:"project_slug"`
	RepoSlug       string                   `json:"repo_slug"`
	RepoID         int64                    `json:"repo_id"`
	SeedCommitSHA  string                   `json:"seed_commit_sha"`
	EditCommitSHA  string                   `json:"edit_commit_sha"`
	Jobs           []releaseGateJobSummary  `json:"jobs"`
	Notifications  int                      `json:"notifications"`
	OutboxTotal    int                      `json:"outbox_total"`
	AuditLineCount int                      `json:"audit_line_count"`
	AuditActions   map[string]int           `json:"audit_actions"`
	Backup         releaseGateBackupSummary `json:"backup"`
	Checks         map[string]bool          `json:"checks"`
}

func requireReleaseGateExecutable(t *testing.T, envName, description string) string {
	t.Helper()
	value := strings.TrimSpace(os.Getenv(envName))
	if value == "" {
		t.Fatalf("release gate prerequisite missing: set %s to %s (run scripts/run_real_release_gate.py to resolve/build prerequisites automatically)", envName, description)
	}
	info, err := os.Stat(value)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		t.Fatalf("release gate prerequisite invalid: %s=%q is not an executable file", envName, value)
	}
	return value
}

func releaseFixtureRequirement(t *testing.T, dir, relative string) []byte {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(relative))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("release gate fixture prerequisite missing: %s: %v (fetch sibling parametron-freecad fixture files with git lfs pull or set PARAMETRON_RELEASE_GATE_FIXTURE)", path, err)
	}
	return data
}

func readReleaseGateFixture(t *testing.T) (string, map[string][]byte, string) {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv("PARAMETRON_RELEASE_GATE_FIXTURE"))
	if dir == "" {
		t.Fatalf("release gate prerequisite missing: set PARAMETRON_RELEASE_GATE_FIXTURE to the sibling parametron-freecad canonical_lifecycle fixture directory")
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Fatalf("release gate fixture directory is unavailable: %s", dir)
	}
	required := []string{
		"prm.project.json", "cube.project.dsl", "prm.cad.json", "prm.semantic-map.json",
		"tables/cube_variants.json", "input/cube.FCStd",
	}
	files := make(map[string][]byte, len(required))
	for _, relative := range required {
		files[relative] = releaseFixtureRequirement(t, dir, relative)
	}
	cadSource := files["input/cube.FCStd"]
	if bytes.HasPrefix(bytes.TrimSpace(cadSource), []byte("version https://git-lfs")) {
		t.Fatalf("release gate fixture %s is a Git LFS pointer, not a real CAD document; run git lfs pull in the parametron-freecad checkout", filepath.Join(dir, "input", "cube.FCStd"))
	}
	if len(cadSource) < 4 || !bytes.HasPrefix(cadSource, []byte("PK")) {
		t.Fatalf("release gate fixture %s is not a real .FCStd ZIP document", filepath.Join(dir, "input", "cube.FCStd"))
	}
	var cadContract struct {
		SourceDocument struct {
			Path        string `json:"path"`
			Fingerprint string `json:"fingerprint"`
		} `json:"sourceDocument"`
	}
	if err := json.Unmarshal(files["prm.cad.json"], &cadContract); err != nil {
		t.Fatalf("release gate fixture prm.cad.json is invalid: %v", err)
	}
	sum := sha256.Sum256(cadSource)
	digest := hex.EncodeToString(sum[:])
	if cadContract.SourceDocument.Path != "input/cube.FCStd" || cadContract.SourceDocument.Fingerprint != "sha256:"+digest {
		t.Fatalf("release gate fixture source fingerprint mismatch: contract=%q actual=sha256:%s", cadContract.SourceDocument.Fingerprint, digest)
	}
	return dir, files, digest
}

func runReleaseGateRunner(t *testing.T, h *harness, engine, freecadRuntime, workDir string) {
	t.Helper()
	t.Setenv("PARAMETRON_FREECAD_RUNTIME", freecadRuntime)
	cfg := runner.Config{
		PDMURL: h.server.URL, Token: runnerToken, Name: "release-gate-runner", OS: "linux",
		EngineVersion: "dev", Adapters: []string{"freecad"}, Capabilities: []string{"engine"}, LicenseSlots: 1, Scope: "global",
		EngineBin: engine, WorkDir: workDir,
		PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond,
		JobTimeout: 180 * time.Second, Once: true,
	}
	if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
		t.Fatalf("release gate runner run: %v", err)
	}
}

func decodeReleaseGateArtifactKey(name string) string {
	switch {
	case name == "prm.report.json":
		return "report"
	case strings.HasSuffix(name, ".csv"):
		return "csv"
	case strings.HasSuffix(name, "prm.export-manifest.json"):
		return "export_manifest"
	case strings.HasSuffix(name, "prm.result.json"):
		return "runtime_result"
	default:
		return ""
	}
}

func validateReleaseGateJob(t *testing.T, h *harness, repoID int64, ctx context.Context, job model.Job) releaseGateJobSummary {
	t.Helper()
	if job.Status != model.JobPassed || job.ExitCode == nil || *job.ExitCode != 0 || job.RunnerID == nil ||
		job.StartedAt == nil || job.FinishedAt == nil {
		t.Fatalf("release gate job %d did not pass cleanly: %+v", job.ID, job)
	}
	if job.RecordPackageID == nil {
		t.Fatalf("release gate job %d has no ingested record package id", job.ID)
	}
	artifactNames := make([]string, 0, len(job.Artifacts))
	byKey := map[string]model.Artifact{}
	var reportData []byte
	for _, artifact := range job.Artifacts {
		data, err := h.objects.Read(ctx, artifact.SHA256)
		if err != nil {
			t.Fatalf("release gate job %d artifact %s unreadable: %v", job.ID, artifact.Name, err)
		}
		if shaHex(data) != artifact.SHA256 || int64(len(data)) != artifact.SizeBytes {
			t.Fatalf("release gate job %d artifact %s checksum/size mismatch", job.ID, artifact.Name)
		}
		if artifact.JobID != job.ID || artifact.RepoID != repoID || artifact.CommitSHA != job.CommitSHA {
			t.Fatalf("release gate job %d artifact association mismatch: %+v", job.ID, artifact)
		}
		if artifact.StorageKey != artifact.SHA256[:2]+"/"+artifact.SHA256 {
			t.Fatalf("release gate job %d artifact storage key mismatch: %+v", job.ID, artifact)
		}
		artifactNames = append(artifactNames, artifact.Name)
		key := decodeReleaseGateArtifactKey(artifact.Name)
		if key == "" {
			t.Fatalf("release gate job %d unexpected artifact name %q", job.ID, artifact.Name)
		}
		if _, exists := byKey[key]; exists {
			t.Fatalf("release gate job %d duplicate %s artifact", job.ID, key)
		}
		byKey[key] = artifact
		if key == "report" {
			reportData = data
		}
	}
	sort.Strings(artifactNames)
	for _, required := range []string{"report", "csv", "export_manifest", "runtime_result"} {
		if _, ok := byKey[required]; !ok {
			t.Fatalf("release gate job %d missing %s artifact (artifacts=%v)", job.ID, required, artifactNames)
		}
	}
	var report struct {
		SchemaVersion string `json:"schemaVersion"`
		Status        string `json:"status"`
		PlanHash      string `json:"planHash"`
		DSLHash       string `json:"dslHash"`
		Jobs          []struct {
			JobID      string `json:"jobId"`
			ProductKey string `json:"productKey"`
		} `json:"jobs"`
		Artifacts []struct {
			ProductID      string `json:"productId"`
			Type           string `json:"type"`
			Filename       string `json:"filename"`
			Path           string `json:"path"`
			ChecksumSHA256 string `json:"checksumSHA256"`
			SizeBytes      int64  `json:"sizeBytes"`
		} `json:"artifacts"`
	}
	if err := json.Unmarshal(reportData, &report); err != nil {
		t.Fatalf("release gate job %d Engine report invalid: %v", job.ID, err)
	}
	if report.SchemaVersion != "1.0" || report.Status != "success" || report.PlanHash == "" || report.DSLHash == "" ||
		len(report.Jobs) != 1 || report.Jobs[0].JobID == "" || report.Jobs[0].ProductKey != "CubeBox" {
		t.Fatalf("release gate job %d unexpected Engine report: %+v", job.ID, report)
	}
	if len(report.Artifacts) != 3 {
		t.Fatalf("release gate job %d Engine report artifacts=%d want 3 (real canonical fixture outputs)", job.ID, len(report.Artifacts))
	}
	reportChecksums := map[string]string{}
	for _, artifact := range report.Artifacts {
		key := decodeReleaseGateArtifactKey(artifact.Path)
		if key == "" || key == "report" {
			t.Fatalf("release gate job %d unexpected report artifact path %q", job.ID, artifact.Path)
		}
		if artifact.ChecksumSHA256 == "" || artifact.SizeBytes <= 0 {
			t.Fatalf("release gate job %d report artifact metadata invalid: %+v", job.ID, artifact)
		}
		reportChecksums[key] = artifact.ChecksumSHA256
	}
	for _, key := range []string{"csv", "export_manifest", "runtime_result"} {
		if reportChecksums[key] != byKey[key].SHA256 {
			t.Fatalf("release gate job %d report artifact %s checksum %q != stored artifact %q", job.ID, key, reportChecksums[key], byKey[key].SHA256)
		}
	}
	// Real FreeCAD boundary assertions: canonical fixture manifest reaches the real
	// runtime with table-driven parameters and native target mutations; the raw
	// runtime result is schema 1.0 succeeded with no derived artifacts (the fixture
	// declares outputs = ["none"]), while Engine-normalized CSV/manifest/report
	// artifacts remain deterministic and checksummed.
	manifestData, err := h.objects.Read(ctx, byKey["export_manifest"].SHA256)
	if err != nil {
		t.Fatalf("release gate job %d read export manifest: %v", job.ID, err)
	}
	var manifest struct {
		SchemaVersion        string `json:"schemaVersion"`
		SourceDocument       string `json:"sourceDocument"`
		ParameterAssignments []struct {
			Target    string  `json:"target"`
			Value     float64 `json:"value"`
			ValueKind string  `json:"valueKind"`
		} `json:"parameterAssignments"`
		PartMutations struct {
			Suppression []struct {
				Object     string `json:"object"`
				Suppressed bool   `json:"suppressed"`
			} `json:"suppression"`
			Visibility []struct {
				Object  string `json:"object"`
				Visible bool   `json:"visible"`
			} `json:"visibility"`
			Deletion []struct {
				Object string `json:"object"`
			} `json:"deletion"`
		} `json:"partMutations"`
		Outputs []any `json:"outputs"`
	}
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		t.Fatalf("release gate job %d export manifest invalid: %v", job.ID, err)
	}
	if manifest.SchemaVersion != "1.0" || manifest.SourceDocument != "source/cube.FCStd" ||
		len(manifest.ParameterAssignments) != 5 || len(manifest.Outputs) != 0 {
		t.Fatalf("release gate job %d unexpected runtime manifest: %+v", job.ID, manifest)
	}
	assignments := map[string]float64{}
	for _, assignment := range manifest.ParameterAssignments {
		assignments[assignment.Target] = assignment.Value
		if assignment.ValueKind != "float" {
			t.Fatalf("release gate job %d unexpected assignment %+v", job.ID, assignment)
		}
	}
	if assignments["VarSet.boxLength"] != 80 || assignments["VarSet.boxWidth"] != 50 ||
		assignments["VarSet.boxHeight"] != 60 || assignments["VarSet.holeDia"] != 18 ||
		assignments["VarSet.boxChamfer"] != 5 {
		t.Fatalf("release gate job %d unexpected parameter assignments: %+v", job.ID, assignments)
	}
	if len(manifest.PartMutations.Suppression) != 2 || len(manifest.PartMutations.Visibility) != 5 ||
		len(manifest.PartMutations.Deletion) != 1 || manifest.PartMutations.Deletion[0].Object != "Body002" {
		t.Fatalf("release gate job %d unexpected native target mutations: %+v", job.ID, manifest.PartMutations)
	}
	resultData, err := h.objects.Read(ctx, byKey["runtime_result"].SHA256)
	if err != nil {
		t.Fatalf("release gate job %d read runtime result: %v", job.ID, err)
	}
	var runtimeResult struct {
		SchemaVersion string `json:"schemaVersion"`
		Status        string `json:"status"`
		Artifacts     []any  `json:"artifacts"`
	}
	if err := json.Unmarshal(resultData, &runtimeResult); err != nil ||
		runtimeResult.SchemaVersion != "1.0" || runtimeResult.Status != "succeeded" || len(runtimeResult.Artifacts) != 0 {
		t.Fatalf("release gate job %d unexpected real FreeCAD runtime result: %+v err=%v", job.ID, runtimeResult, err)
	}
	csvData, err := h.objects.Read(ctx, byKey["csv"].SHA256)
	if err != nil || !bytes.Contains(csvData, []byte("large,80,50,60,18,5")) {
		t.Fatalf("release gate job %d unexpected normalized CSV: %q err=%v", job.ID, csvData, err)
	}

	// Record package ingestion/query and normalized-versus-raw evidence boundary.
	packageBody := h.do(t, "GET", fmt.Sprintf("/api/v1/jobs/%d/record-package", job.ID), bootstrapToken, nil)
	packageBody.expect(t, 200, "job record package")
	var pkg model.RecordPackage
	if err := json.Unmarshal(packageBody.body, &pkg); err != nil {
		t.Fatalf("release gate job %d decode package: %v", job.ID, err)
	}
	if pkg.ID != *job.RecordPackageID || pkg.JobID != job.ID || pkg.RepoID != repoID || pkg.CommitSHA != job.CommitSHA ||
		pkg.SchemaVersion != "1.0" || pkg.PackageKey != "engine-run:"+report.PlanHash || pkg.RecordCount <= 0 ||
		pkg.RawEvidenceCount <= 0 || len(pkg.Records) != pkg.RecordCount || len(pkg.RawEvidence) != pkg.RawEvidenceCount {
		t.Fatalf("release gate job %d unexpected package: id=%d job=%d key=%q records=%d/%d raw=%d/%d",
			job.ID, pkg.ID, pkg.JobID, pkg.PackageKey, len(pkg.Records), pkg.RecordCount, len(pkg.RawEvidence), pkg.RawEvidenceCount)
	}
	familySet := map[string]bool{}
	artifactRecords := 0
	verificationOutcome := ""
	for _, record := range pkg.Records {
		familySet[record.Family] = true
		if strings.HasPrefix(record.ContractPath, "raw/") {
			t.Fatalf("release gate job %d normalized record leaked raw path %q", job.ID, record.ContractPath)
		}
		if record.PayloadSHA256 == "" {
			t.Fatalf("release gate job %d normalized record missing payload digest: %+v", job.ID, record)
		}
		if record.Family == "artifact" {
			artifactRecords++
		}
		if record.Family == "verification" {
			if record.VerificationOutcome == "" {
				t.Fatalf("release gate job %d verification record missing outcome: %+v", job.ID, record)
			}
			verificationOutcome = record.VerificationOutcome
		}
	}
	for _, family := range []string{"execution", "artifact", "observation", "verification"} {
		if !familySet[family] {
			t.Fatalf("release gate job %d package missing family %q: %+v", job.ID, family, familySet)
		}
	}
	if artifactRecords != 3 {
		t.Fatalf("release gate job %d artifact records=%d want 3", job.ID, artifactRecords)
	}
	rawRuntimePresent := false
	for _, raw := range pkg.RawEvidence {
		if !strings.HasPrefix(raw.ContractPath, "raw/") || raw.SHA256 == "" || raw.SizeBytes <= 0 {
			t.Fatalf("release gate job %d invalid raw evidence boundary: %+v", job.ID, raw)
		}
		if raw.ContractPath == "raw/runtime/prm.result.json" {
			rawRuntimePresent = true
		}
	}
	if !rawRuntimePresent {
		t.Fatalf("release gate job %d raw evidence missing raw/runtime/prm.result.json", job.ID)
	}
	listBody := h.do(t, "GET", fmt.Sprintf("/api/v1/repos/%d/record-packages?job_id=%d", repoID, job.ID), bootstrapToken, nil)
	listBody.expect(t, 200, "list record packages")
	var packageList service.RecordPackageListResult
	if err := json.Unmarshal(listBody.body, &packageList); err != nil || packageList.Total != 1 || packageList.Packages[0].ID != pkg.ID {
		t.Fatalf("release gate job %d package list = %+v err=%v", job.ID, packageList, err)
	}
	recordsBody := h.do(t, "GET", fmt.Sprintf("/api/v1/projects/%s/records?job_id=%d&limit=200", releaseGateProjectSlug, job.ID), bootstrapToken, nil)
	recordsBody.expect(t, 200, "query project records")
	var recordList service.RecordListResult
	if err := json.Unmarshal(recordsBody.body, &recordList); err != nil || recordList.Total != pkg.RecordCount || len(recordList.Records) != pkg.RecordCount {
		t.Fatalf("release gate job %d record query total=%d records=%d want=%d err=%v", job.ID, recordList.Total, len(recordList.Records), pkg.RecordCount, err)
	}
	verifyBody := h.do(t, "GET", fmt.Sprintf("/api/v1/repos/%d/records?package_id=%d&family=verification&limit=200", repoID, pkg.ID), bootstrapToken, nil)
	verifyBody.expect(t, 200, "query verification records")
	var verificationList service.RecordListResult
	if err := json.Unmarshal(verifyBody.body, &verificationList); err != nil || len(verificationList.Records) == 0 {
		t.Fatalf("release gate job %d verification query = %+v err=%v", job.ID, verificationList, err)
	}
	families := make([]string, 0, len(familySet))
	for family := range familySet {
		families = append(families, family)
	}
	sort.Strings(families)
	return releaseGateJobSummary{
		JobID: job.ID, Status: string(job.Status), ExitCode: *job.ExitCode,
		DSLHash: report.DSLHash, PlanHash: report.PlanHash, ArtifactNames: artifactNames,
		RelocationStableChecksums: map[string]string{
			"csv": byKey["csv"].SHA256, "export_manifest": byKey["export_manifest"].SHA256,
			"runtime_result": byKey["runtime_result"].SHA256,
		},
		RecordPackageID: pkg.ID, PackageKey: pkg.PackageKey, RecordCount: pkg.RecordCount,
		RawEvidenceCount: pkg.RawEvidenceCount, ArtifactRecordCount: artifactRecords,
		RecordFamilies: families, VerificationOutcome: verificationOutcome,
	}
}

func TestRealEngineFreeCADReleaseGate(t *testing.T) {
	if strings.TrimSpace(os.Getenv("PARAMETRON_RELEASE_GATE")) != "1" {
		t.Skip("real Engine+FreeCAD release gate skipped; run scripts/run_real_release_gate.py or set PARAMETRON_RELEASE_GATE=1 with built Engine/FreeCAD/PDM prerequisites")
	}
	engine := requireReleaseGateExecutable(t, "PARAMETRON_ENGINE_BIN", "the built sibling Engine CLI")
	freecadRuntime := requireReleaseGateExecutable(t, "PARAMETRON_FREECAD_RUNTIME", "the real parametron-freecad launcher")
	pdmBin := requireReleaseGateExecutable(t, "PARAMETRON_PDM_BIN", "the built parametron-pdm CLI for backup/restore validation")
	reportPath := strings.TrimSpace(os.Getenv("PARAMETRON_RELEASE_GATE_REPORT"))
	if reportPath == "" {
		t.Fatalf("release gate prerequisite missing: set PARAMETRON_RELEASE_GATE_REPORT to the harness report output path")
	}
	fixtureDir, fixtureFiles, fixtureSHA := readReleaseGateFixture(t)
	h := newHarness(t)
	ctx := context.Background()
	checks := map[string]bool{
		"engine_cli_resolved": true, "freecad_runtime_resolved": true, "fixture_validated": true,
	}

	// Create project/repository, seed canonical real FreeCAD fixture, edit via checkout/check-in.
	body := h.do(t, "POST", "/api/v1/projects", bootstrapToken, map[string]any{
		"slug": releaseGateProjectSlug, "name": "Release Gate Project",
	})
	body.expect(t, 201, "create release gate project")
	var project model.Project
	if err := json.Unmarshal(body.body, &project); err != nil || project.ID <= 0 {
		t.Fatalf("decode release gate project: %+v err=%v", project, err)
	}
	body = h.do(t, "POST", "/api/v1/projects/"+releaseGateProjectSlug+"/repos", bootstrapToken, map[string]any{"slug": releaseGateRepoSlug})
	body.expect(t, 201, "create release gate repository")
	var repo model.Repository
	if err := json.Unmarshal(body.body, &repo); err != nil {
		t.Fatalf("decode release gate repo: %v", err)
	}
	repoID := repo.ID
	repoBase := fmt.Sprintf("/api/v1/repos/%d", repoID)
	paths := make([]string, 0, len(fixtureFiles))
	for path := range fixtureFiles {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	changes := make([]map[string]any, 0, len(paths))
	for _, path := range paths {
		digest := h.uploadObject(t, repoID, fixtureFiles[path])
		changes = append(changes, map[string]any{"path": path, "action": "add", "sha256": digest})
	}
	seedCheckout := h.checkout(t, repoID, paths...)
	seed := h.checkin(t, repoID, "", "release-gate-seed", changes)
	h.releaseLocks(t, repoID, seedCheckout.LockGroupID)
	seedCommit := seed.CommitSHA
	if len(seedCommit) != 40 || len(seed.ChangedPaths) != len(paths) {
		t.Fatalf("release gate seed checkin malformed: %+v", seed)
	}
	originalDSL := fixtureFiles["cube.project.dsl"]
	editedDSL := bytes.Replace(originalDSL,
		[]byte("// Canonical FreeCAD lifecycle fixture:"),
		[]byte("// Canonical FreeCAD lifecycle fixture (release gate checkout/check-in edit):"), 1)
	if bytes.Equal(originalDSL, editedDSL) {
		t.Fatal("release gate DSL edit marker was not found")
	}
	editedDigest := h.uploadObject(t, repoID, editedDSL)
	editBranch := "release-gate-edit"
	body = h.do(t, "POST", repoBase+"/branches", bootstrapToken, map[string]any{
		"name": editBranch, "start_point": "main",
	})
	body.expect(t, 201, "create release gate edit branch")
	editCheckoutBody := h.do(t, "POST", repoBase+"/checkout", bootstrapToken, map[string]any{
		"branch": editBranch, "paths": []string{"cube.project.dsl"},
	})
	editCheckoutBody.expect(t, 200, "checkout release gate edit branch")
	var editCheckout checkoutHTTP
	if err := json.Unmarshal(editCheckoutBody.body, &editCheckout); err != nil || editCheckout.Branch != editBranch {
		t.Fatalf("decode release gate edit checkout: %+v err=%v", editCheckout, err)
	}
	editBody := h.do(t, "POST", repoBase+"/checkin", bootstrapToken, map[string]any{
		"branch": editBranch, "base_commit_sha": seedCommit, "idempotency_key": "release-gate-edit",
		"changes": []map[string]any{{"path": "cube.project.dsl", "action": "modify", "sha256": editedDigest}},
	})
	editBody.expect(t, 200, "checkin release gate edit branch")
	var edit checkinHTTP
	if err := json.Unmarshal(editBody.body, &edit); err != nil {
		t.Fatalf("decode release gate edit checkin: %v", err)
	}
	h.releaseLocks(t, repoID, editCheckout.LockGroupID)
	editCommit := edit.CommitSHA
	if editCommit == seedCommit || edit.Branch != editBranch || len(edit.ChangedPaths) != 1 || edit.ChangedPaths[0] != "cube.project.dsl" {
		t.Fatalf("release gate edit checkin malformed: %+v", edit)
	}
	checks["checkout_checkin_flow"] = true

	// Notifications and audit evidence: assign owner + a non-actor reviewer to
	// mechanical team, create issue (enqueues notification; actor exclusion means
	// the owner who created it is not notified, while the reviewer is), dispatch,
	// query in-app/outbox/audit export.
	reviewer, err := h.store.CreateUser(ctx, "release-gate-reviewer", "release-gate-reviewer@example.test", false)
	if err != nil {
		t.Fatalf("create release gate reviewer: %v", err)
	}
	body = h.do(t, "PUT", "/api/v1/projects/"+releaseGateProjectSlug+"/teams/mechanical/members", bootstrapToken, map[string]any{
		"user_ids": []int64{h.user.ID, reviewer.ID},
	})
	body.expect(t, 200, "assign release gate owner and reviewer to mechanical team")
	body = h.do(t, "POST", repoBase+"/work-items", bootstrapToken, map[string]any{
		"issue_type": "defect", "title": "Release gate real Engine+FreeCAD execution",
	})
	body.expect(t, 201, "create release gate issue")
	var issue model.WorkItem
	if err := json.Unmarshal(body.body, &issue); err != nil || issue.Number != 1 {
		t.Fatalf("decode release gate issue: %+v err=%v", issue, err)
	}
	if _, err := h.service.ReplaceTeamMembers(ctx, h.user, releaseGateProjectSlug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{reviewer.ID}}, validationMeta()); err != nil {
		t.Fatalf("assign release gate reviewer to managers: %v", err)
	}
	body = h.do(t, "POST", repoBase+"/pull-requests", bootstrapToken, map[string]any{
		"title": "Release gate edit", "body": "Real release gate edit through PR approval",
		"source_branch": editBranch, "target_branch": "main",
	})
	body.expect(t, 201, "create release gate pull request")
	var pr model.WorkItem
	if err := json.Unmarshal(body.body, &pr); err != nil || pr.Number <= 0 || pr.SourceBranch != editBranch || pr.HeadSHA != editCommit {
		t.Fatalf("decode release gate pull request: %+v err=%v", pr, err)
	}
	if _, err := h.service.AddPullRequestReview(ctx, reviewer, repoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, validationMeta()); err != nil {
		t.Fatalf("approve release gate pull request: %v", err)
	}
	body = h.do(t, "POST", fmt.Sprintf("%s/pull-requests/%d/release", repoBase, pr.Number), bootstrapToken, map[string]any{})
	body.expect(t, 200, "release gate pull request merge")
	var released model.WorkItem
	if err := json.Unmarshal(body.body, &released); err != nil || released.State != "released" {
		t.Fatalf("decode release gate released pull request: %+v err=%v", released, err)
	}
	mainHead, exists, err := gitstore.Head(ctx, gitstore.BarePath(filepath.Join(h.dataDir, "git"), repoID), "main")
	if err != nil || !exists || mainHead != editCommit {
		t.Fatalf("release gate main head after merge=%q exists=%v err=%v want=%q", mainHead, exists, err, editCommit)
	}
	dispatch, err := h.service.DispatchNotifications(ctx, time.Now().UTC().Add(2*time.Hour), 100)
	if err != nil || dispatch.Notifications < 1 {
		t.Fatalf("release gate notification dispatch = %+v err=%v", dispatch, err)
	}
	notificationsBody := h.do(t, "GET", fmt.Sprintf("/api/v1/notifications?project_id=%d&limit=200", project.ID), bootstrapToken, nil)
	notificationsBody.expect(t, 200, "list notifications")
	var notifications struct {
		Notifications []model.Notification `json:"notifications"`
	}
	if err := json.Unmarshal(notificationsBody.body, &notifications); err != nil || len(notifications.Notifications) == 0 {
		t.Fatalf("release gate notifications missing: %v body=%s", err, notificationsBody.body)
	}
	for _, item := range notifications.Notifications {
		if item.EventType == "issue.opened" {
			t.Fatalf("release gate actor received own issue.opened notification: %+v", item)
		}
	}
	reviewerNotifications, err := h.service.ListNotifications(ctx, reviewer, service.NotificationListFilter{
		ProjectID: project.ID, Limit: 200,
	})
	if err != nil || len(reviewerNotifications) == 0 {
		t.Fatalf("release gate reviewer notifications missing: %+v err=%v", reviewerNotifications, err)
	}
	foundIssueNotification := false
	for _, item := range reviewerNotifications {
		if item.EventType == "issue.opened" && item.RecipientUserID == reviewer.ID &&
			item.TargetType == "work_item" && item.TargetID == fmt.Sprintf("%d", issue.Number) {
			foundIssueNotification = true
		}
	}
	if !foundIssueNotification {
		t.Fatalf("release gate non-actor reviewer notifications lack issue.opened for issue #%d: %+v", issue.Number, reviewerNotifications)
	}
	outboxBody := h.do(t, "GET", "/api/v1/projects/"+releaseGateProjectSlug+"/notification-outbox?event_type=issue.opened&limit=50", bootstrapToken, nil)
	outboxBody.expect(t, 200, "list notification outbox")
	var outbox model.NotificationOutboxObservationList
	if err := json.Unmarshal(outboxBody.body, &outbox); err != nil || outbox.Total < 1 || len(outbox.Outbox) < 1 ||
		outbox.Outbox[0].Status != "dispatched" {
		t.Fatalf("release gate outbox observation = %+v err=%v", outbox, err)
	}
	checks["notifications"] = true

	// Run two real Engine+FreeCAD jobs for the same edited commit; assert
	// deterministic normalized/relocation-stable evidence boundaries without
	// comparing .FCStd archive bytes.
	triggerJob := func(key string) model.Job {
		body := h.do(t, "POST", repoBase+"/jobs", bootstrapToken, map[string]any{
			"commit_sha": editCommit, "required_engine_version": "dev", "required_adapters": []string{"freecad"},
		})
		body.expect(t, 201, "trigger release gate job "+key)
		var job model.Job
		if err := json.Unmarshal(body.body, &job); err != nil {
			t.Fatalf("decode release gate job %s: %v", key, err)
		}
		return job
	}
	getJob := func(id int64) model.Job {
		body := h.do(t, "GET", fmt.Sprintf("/api/v1/jobs/%d", id), bootstrapToken, nil)
		body.expect(t, 200, "get release gate job")
		var job model.Job
		if err := json.Unmarshal(body.body, &job); err != nil {
			t.Fatalf("decode release gate job %d: %v", id, err)
		}
		return job
	}
	workDir := filepath.Join(t.TempDir(), "release-gate-runner-work")
	firstJob := triggerJob("first")
	runReleaseGateRunner(t, h, engine, freecadRuntime, workDir)
	firstCompleted := getJob(firstJob.ID)
	firstSummary := validateReleaseGateJob(t, h, repoID, ctx, firstCompleted)
	secondJob := triggerJob("second")
	runReleaseGateRunner(t, h, engine, freecadRuntime, workDir)
	secondCompleted := getJob(secondJob.ID)
	secondSummary := validateReleaseGateJob(t, h, repoID, ctx, secondCompleted)
	if secondCompleted.ID == firstCompleted.ID {
		t.Fatal("release gate jobs not distinct")
	}
	if firstSummary.DSLHash != secondSummary.DSLHash {
		t.Fatalf("release gate DSL identity changed across jobs: %q != %q", firstSummary.DSLHash, secondSummary.DSLHash)
	}
	for key, firstChecksum := range firstSummary.RelocationStableChecksums {
		if secondSummary.RelocationStableChecksums[key] != firstChecksum {
			t.Fatalf("release gate relocation-stable artifact %s changed: %q != %q", key, firstChecksum, secondSummary.RelocationStableChecksums[key])
		}
	}
	if firstSummary.RecordCount != secondSummary.RecordCount || firstSummary.RawEvidenceCount != secondSummary.RawEvidenceCount ||
		firstSummary.ArtifactRecordCount != secondSummary.ArtifactRecordCount ||
		strings.Join(firstSummary.RecordFamilies, ",") != strings.Join(secondSummary.RecordFamilies, ",") ||
		firstSummary.VerificationOutcome != secondSummary.VerificationOutcome {
		t.Fatalf("release gate normalized record package boundaries changed across jobs: first=%+v second=%+v", firstSummary, secondSummary)
	}
	checks["real_engine_freecad_execution"] = true
	checks["record_package_ingestion_and_query"] = true
	checks["deterministic_normalized_evidence_boundaries"] = true
	checks["artifact_upload_checksums"] = true

	// Audit JSONL export after checkout/check-in, jobs, notifications, and record
	// package ingestion verifies complete append-only evidence and required actions.
	auditLineBody := h.do(t, "GET", "/api/v1/projects/"+releaseGateProjectSlug+"/audit-events?format=jsonl", bootstrapToken, nil)
	auditLineBody.expect(t, 200, "audit JSONL export")
	if !strings.HasPrefix(auditLineBody.header.Get("Content-Type"), "application/x-ndjson") {
		t.Fatalf("release gate audit export content-type = %q", auditLineBody.header.Get("Content-Type"))
	}
	auditLines := strings.Split(strings.TrimSuffix(string(auditLineBody.body), "\n"), "\n")
	auditActions := map[string]int{}
	previousAuditID := int64(0)
	for _, line := range auditLines {
		var event model.AuditEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil || event.ID <= previousAuditID || event.Action == "" {
			t.Fatalf("release gate audit JSONL invalid line: %q err=%v", line, err)
		}
		previousAuditID = event.ID
		auditActions[event.Action]++
	}
	for _, action := range []string{"project.created", "repo.created", "policy_compiled", "repo.checkin", "job.queued", "job.picked", "job.completed", "issue.opened", "notification.dispatched"} {
		if auditActions[action] == 0 {
			t.Fatalf("release gate audit missing %q: %+v", action, auditActions)
		}
	}
	checks["notifications_and_audit"] = true

	// Backup/verify/restore validation through the PDM CLI and restored state.
	backupDir := filepath.Join(t.TempDir(), "release-gate-backup")
	restoredDir := filepath.Join(t.TempDir(), "release-gate-restored")
	runPDM := func(args ...string) string {
		command := exec.Command(pdmBin, args...)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("release gate PDM CLI %v failed: %v\n%s", args, err, output)
		}
		return string(output)
	}
	createOutput := runPDM("backup", "create", "--data-dir", h.dataDir, "--out", backupDir)
	if _, err := os.Stat(filepath.Join(backupDir, "manifest.json")); err != nil {
		t.Fatalf("release gate backup manifest missing: %v output=%s", err, createOutput)
	}
	verifyOutput := runPDM("backup", "verify", "--backup", backupDir)
	if strings.TrimSpace(verifyOutput) == "" {
		t.Fatal("release gate backup verify returned empty output")
	}
	restoreOutput := runPDM("restore", "--backup", backupDir, "--data-dir", restoredDir)
	if strings.TrimSpace(restoreOutput) == "" {
		t.Fatal("release gate restore returned empty output")
	}
	restoredDBPath := filepath.Join(restoredDir, "pdm.db")
	restoredDB, err := storage.Open(restoredDBPath)
	if err != nil {
		t.Fatalf("release gate open restored DB: %v", err)
	}
	defer restoredDB.Close()
	var restoredProjects, restoredRepos, restoredJobs, restoredPackages, restoredRecords, restoredAuditRestore, restoredNotifications int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE slug = ?`, releaseGateProjectSlug).Scan(&restoredProjects); err != nil || restoredProjects != 1 {
		t.Fatalf("release gate restored project count=%d err=%v", restoredProjects, err)
	}
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM repositories WHERE slug = ? AND project_id IN (SELECT id FROM projects WHERE slug = ?)`, releaseGateRepoSlug, releaseGateProjectSlug).Scan(&restoredRepos); err != nil || restoredRepos != 1 {
		t.Fatalf("release gate restored repo count=%d err=%v", restoredRepos, err)
	}
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE id IN (?, ?) AND status = 'passed'`, firstJob.ID, secondJob.ID).Scan(&restoredJobs); err != nil || restoredJobs != 2 {
		t.Fatalf("release gate restored passed jobs=%d err=%v", restoredJobs, err)
	}
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_packages WHERE job_id IN (?, ?)`, firstJob.ID, secondJob.ID).Scan(&restoredPackages); err != nil || restoredPackages != 2 {
		t.Fatalf("release gate restored record packages=%d err=%v", restoredPackages, err)
	}
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM normalized_records WHERE job_id IN (?, ?)`, firstJob.ID, secondJob.ID).Scan(&restoredRecords); err != nil || restoredRecords != firstSummary.RecordCount+secondSummary.RecordCount {
		t.Fatalf("release gate restored normalized records=%d want=%d err=%v", restoredRecords, firstSummary.RecordCount+secondSummary.RecordCount, err)
	}
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'restore.completed'`).Scan(&restoredAuditRestore); err != nil || restoredAuditRestore != 1 {
		t.Fatalf("release gate restored restore.completed=%d err=%v", restoredAuditRestore, err)
	}
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications`).Scan(&restoredNotifications); err != nil || restoredNotifications < 1 {
		t.Fatalf("release gate restored notifications=%d err=%v", restoredNotifications, err)
	}
	restoredHead, exists, err := gitstore.Head(ctx, gitstore.BarePath(filepath.Join(restoredDir, "git"), repoID), "main")
	if err != nil || !exists || restoredHead != editCommit {
		t.Fatalf("release gate restored git head=%q exists=%v err=%v want=%q", restoredHead, exists, err, editCommit)
	}
	restoredObjects := objstore.NewLocal(filepath.Join(restoredDir, "objects"))
	restoredSummaryArtifact := firstCompleted.Artifacts[0]
	restoredArtifactData, err := restoredObjects.Read(ctx, restoredSummaryArtifact.SHA256)
	if err != nil || shaHex(restoredArtifactData) != restoredSummaryArtifact.SHA256 {
		t.Fatalf("release gate restored artifact object missing/corrupt: %v", err)
	}
	checks["backup_verify_restore"] = true

	for name, passed := range checks {
		if !passed {
			t.Fatalf("release gate check %s failed", name)
		}
	}
	report := releaseGateReport{
		SchemaVersion: "1.0", Status: "passed", Gate: "real-engine-freecad-release",
		EngineBin: engine, FreecadRuntime: freecadRuntime, PdmBin: pdmBin,
		FixtureDir: fixtureDir, FixtureSHA256: fixtureSHA,
		ProjectSlug: releaseGateProjectSlug, RepoSlug: releaseGateRepoSlug, RepoID: repoID,
		SeedCommitSHA: seedCommit, EditCommitSHA: editCommit,
		Jobs:          []releaseGateJobSummary{firstSummary, secondSummary},
		Notifications: len(notifications.Notifications), OutboxTotal: outbox.Total,
		AuditLineCount: len(auditLines), AuditActions: auditActions,
		Backup: releaseGateBackupSummary{
			BackupDir: backupDir, RestoredDir: restoredDir, RestoreAudit: restoredAuditRestore,
			RestoredDBPath: restoredDBPath, RestoredHeadSHA: restoredHead,
			RestoredObjects: len(listRestoredObjectFiles(t, restoredDir)),
		},
		Checks: checks,
	}
	if err := os.MkdirAll(filepath.Dir(reportPath), 0o755); err != nil {
		t.Fatalf("release gate report directory: %v", err)
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("release gate report encode: %v", err)
	}
	if err := os.WriteFile(reportPath, append(encoded, '\n'), 0o644); err != nil {
		t.Fatalf("release gate report write: %v", err)
	}
}

func listRestoredObjectFiles(t *testing.T, restoredDir string) []string {
	t.Helper()
	root := filepath.Join(restoredDir, "objects")
	entries := []string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		entries = append(entries, path)
		return nil
	})
	if err != nil {
		t.Fatalf("walk restored objects: %v", err)
	}
	return entries
}
