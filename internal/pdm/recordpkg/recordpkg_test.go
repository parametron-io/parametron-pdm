package recordpkg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func sha256Of(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func testRecordPayload(family, recordKey, identityID string, extra map[string]any) []byte {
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
			"Inputs":         []any{map[string]any{"Kind": "dsl", "Identity": "model-1"}},
		},
	}
	for key, value := range extra {
		payload[key] = value
	}
	data, _ := json.Marshal(payload)
	return data
}

type packageTestFixture struct {
	manifestData []byte
	files        []FileInfo
	contents     map[string][]byte
}

func buildValidPackageTest(t *testing.T) packageTestFixture {
	t.Helper()
	execID := strings.Repeat("a", 64)
	artifactID := strings.Repeat("b", 64)
	obsID := strings.Repeat("c", 64)
	records := []manifestRecordEntry{
		{Family: "execution", ContractPath: "records/prm.execution-record.json", RecordKey: "r-exec", IdentityID: execID},
		{Family: "artifact", ContractPath: "records/artifacts/" + artifactID + "/prm.artifact-record.json", RecordKey: "r-art", IdentityID: artifactID},
		{Family: "observation", ContractPath: "records/outcomes/out-1/prm.observation-record.json", RecordKey: "r-obs", IdentityID: obsID},
	}
	contents := map[string][]byte{}
	contents["records/prm.execution-record.json"] = testRecordPayload("execution", "r-exec", execID, map[string]any{
		"execution": map[string]any{"outcome": "succeeded"}, "jobs": []any{}, "relatedRecords": map[string]any{},
	})
	contents["records/artifacts/"+artifactID+"/prm.artifact-record.json"] = testRecordPayload("artifact", "r-art", artifactID, map[string]any{
		"artifact": map[string]any{"class": "verified_artifact", "type": "step", "path": "products/Box/Box.step", "filename": "Box.step", "checksumSha256": strings.Repeat("d", 64)},
	})
	contents["records/outcomes/out-1/prm.observation-record.json"] = testRecordPayload("observation", "r-obs", obsID, map[string]any{
		"observation": map[string]any{"facts": []any{map[string]any{"kind": "parameter", "key": "length"}}},
	})
	contents["raw/prm.report.json"] = []byte(`{"status":"success"}`)
	contents["raw/outcomes/out-1/runtime/prm.result.json"] = []byte(`{"status":"succeeded"}`)
	contents["artifacts/files/products/Box/Box.step"] = []byte("step bytes")
	manifest := manifestDoc{
		SchemaVersion: "1.0",
		PackageKey:    "engine-run:plan-1",
		LayoutVersion: "1.0",
		Records:       records,
		Artifacts:     []manifestArtifactEntry{{ContractPath: "artifacts/files/products/Box/Box.step"}},
		RawEvidence: []manifestRawEntry{
			{ContractPath: "raw/prm.report.json"},
			{ContractPath: "raw/outcomes/out-1/runtime/prm.result.json"},
		},
	}
	manifestData, _ := json.Marshal(manifest)
	manifestData = append(manifestData, '\n')
	contents["prm.record-package.json"] = manifestData
	files := make([]FileInfo, 0, len(contents))
	for path, content := range contents {
		files = append(files, FileInfo{ContractPath: path, SHA256: sha256Of(content), SizeBytes: int64(len(content))})
	}
	return packageTestFixture{manifestData: manifestData, files: files, contents: contents}
}

func TestValidateAcceptsBoundedFamiliesRawEvidenceAndOutcomeScopes(t *testing.T) {
	fixture := buildValidPackageTest(t)
	pkg, err := Validate(fixture.manifestData, fixture.files, fixture.contents)
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if pkg.SchemaVersion != "1.0" || pkg.LayoutVersion != "1.0" || pkg.PackageKey != "engine-run:plan-1" ||
		pkg.RecordCount != 3 || pkg.RawEvidenceCount != 2 || pkg.ArtifactFileCount != 1 {
		t.Fatalf("unexpected package: %+v", pkg)
	}
	if len(pkg.Records) != 3 || pkg.Records[0].Family != "execution" || pkg.Records[1].Family != "artifact" ||
		pkg.Records[2].Family != "observation" || pkg.Records[2].OutcomeKey != "out-1" {
		t.Fatalf("unexpected records: %+v", pkg.Records)
	}
	if pkg.Records[0].PlanHash != "hash-1" || pkg.Records[0].SourceRevisionID != "rev-1" ||
		len(pkg.Records[0].InputKinds) != 1 || pkg.Records[0].InputKinds[0] != "dsl" ||
		pkg.Records[1].ArtifactChecksum != strings.Repeat("d", 64) {
		t.Fatalf("unexpected extracted provenance/artifact fields: %+v", pkg.Records)
	}
	if pkg.RawEvidence[0].ContractPath != "raw/prm.report.json" || pkg.RawEvidence[0].OutcomeKey != "" ||
		pkg.RawEvidence[1].ContractPath != "raw/outcomes/out-1/runtime/prm.result.json" || pkg.RawEvidence[1].OutcomeKey != "out-1" {
		t.Fatalf("unexpected raw evidence: %+v", pkg.RawEvidence)
	}
}

func TestValidateRejectsDeterministicBoundaryViolations(t *testing.T) {
	base := buildValidPackageTest(t)
	// Manifest schema version.
	withSchema := func(version string) ([]byte, map[string][]byte) {
		var manifest manifestDoc
		_ = json.Unmarshal(base.manifestData, &manifest)
		manifest.SchemaVersion = version
		data, _ := json.Marshal(manifest)
		contents := map[string][]byte{}
		for k, v := range base.contents {
			contents[k] = append([]byte(nil), v...)
		}
		contents["prm.record-package.json"] = data
		return data, contents
	}
	schemaData, schemaContents := withSchema("9.9")
	schemaFiles := replaceFileInfo(base.files, "prm.record-package.json", schemaData)
	if _, err := Validate(schemaData, schemaFiles, schemaContents); err == nil || err.Code != "unsupported_schema_version" {
		t.Fatalf("schema version error = %+v", err)
	}
	// Missing record object bytes.
	contentsMissing := map[string][]byte{}
	for k, v := range base.contents {
		if k != "records/prm.execution-record.json" {
			contentsMissing[k] = v
		}
	}
	if _, err := Validate(base.manifestData, base.files, contentsMissing); err == nil || err.Code != "object_missing" {
		t.Fatalf("missing object error = %+v", err)
	}
	// Duplicate record identity.
	var manifest manifestDoc
	_ = json.Unmarshal(base.manifestData, &manifest)
	dupManifest := manifest
	dupManifest.Records = append([]manifestRecordEntry{}, manifest.Records...)
	dupExecID := manifest.Records[0].IdentityID
	dupManifest.Records = append(dupManifest.Records, manifestRecordEntry{
		Family: "failure", ContractPath: "records/prm.failure-record.json", RecordKey: "r-fail", IdentityID: dupExecID,
	})
	dupData, _ := json.Marshal(dupManifest)
	dupContents := map[string][]byte{}
	for k, v := range base.contents {
		dupContents[k] = v
	}
	dupContents["prm.record-package.json"] = dupData
	dupContents["records/prm.failure-record.json"] = testRecordPayload("failure", "r-fail", dupExecID, map[string]any{
		"failure": map[string]any{"class": "runtime", "message": "boom"},
	})
	dupFiles := replaceFileInfo(base.files, "prm.record-package.json", dupData)
	dupFiles = replaceFileInfo(dupFiles, "records/prm.failure-record.json", dupContents["records/prm.failure-record.json"])
	if _, err := Validate(dupData, dupFiles, dupContents); err == nil || err.Code != "duplicate_record_identity" {
		t.Fatalf("duplicate identity error = %+v", err)
	}
	// Invalid raw evidence path.
	rawManifest := manifest
	rawManifest.RawEvidence = append([]manifestRawEntry{}, manifest.RawEvidence...)
	rawManifest.RawEvidence = append(rawManifest.RawEvidence, manifestRawEntry{ContractPath: "raw/unknown/file.json"})
	rawData, _ := json.Marshal(rawManifest)
	rawContents := map[string][]byte{}
	for k, v := range base.contents {
		rawContents[k] = v
	}
	rawContents["prm.record-package.json"] = rawData
	rawContents["raw/unknown/file.json"] = []byte("{}")
	rawFiles := replaceFileInfo(base.files, "prm.record-package.json", rawData)
	rawFiles = append(rawFiles, FileInfo{ContractPath: "raw/unknown/file.json", SHA256: sha256Of([]byte("{}")), SizeBytes: 2})
	if _, err := Validate(rawData, rawFiles, rawContents); err == nil || err.Code != "invalid_raw_evidence_path" {
		t.Fatalf("invalid raw path error = %+v", err)
	}
	// Record identity mismatch between manifest and payload.
	var execPayload map[string]any
	_ = json.Unmarshal(base.contents["records/prm.execution-record.json"], &execPayload)
	execPayload["identity"].(map[string]any)["ID"] = strings.Repeat("e", 64)
	mismatchPayload, _ := json.Marshal(execPayload)
	mismatchContents := map[string][]byte{}
	for k, v := range base.contents {
		mismatchContents[k] = v
	}
	mismatchContents["records/prm.execution-record.json"] = mismatchPayload
	mismatchFiles := replaceFileInfo(base.files, "records/prm.execution-record.json", mismatchPayload)
	if _, err := Validate(base.manifestData, mismatchFiles, mismatchContents); err == nil || err.Code != "record_identity_mismatch" {
		t.Fatalf("identity mismatch error = %+v", err)
	}
}

func replaceFileInfo(files []FileInfo, path string, content []byte) []FileInfo {
	out := append([]FileInfo{}, files...)
	for i := range out {
		if out[i].ContractPath == path {
			out[i].SHA256 = sha256Of(content)
			out[i].SizeBytes = int64(len(content))
			return out
		}
	}
	return append(out, FileInfo{ContractPath: path, SHA256: sha256Of(content), SizeBytes: int64(len(content))})
}
