package recordpkg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Package is a validated Engine record package ready for PDM persistence.
type Package struct {
	SchemaVersion     string
	PackageKey        string
	LayoutVersion     string
	OwnershipJSON     string
	ManifestJSON      []byte
	ManifestSHA256    string
	RecordCount       int
	RawEvidenceCount  int
	ArtifactFileCount int
	Records           []Record
	RawEvidence       []RawEvidence
	ArtifactFiles     []ArtifactFile
}

// Record is one validated normalized record from an accepted package.
type Record struct {
	Sequence            int
	Family              string
	OutcomeKey          string
	RecordKey           string
	IdentityID          string
	IdentityAlgorithm   string
	ContractPath        string
	PayloadJSON         string
	PayloadSHA256       string
	ProvenanceJSON      string
	SourceRevisionID    string
	PlanID              string
	PlanHash            string
	InputKinds          []string
	InputIdentities     []string
	Inputs              []RecordInput
	VerificationOutcome string
	FailureClass        string
	ArtifactPath        string
	ArtifactFilename    string
	ArtifactChecksum    string
}

// RecordInput is one normalized provenance input entry indexed for queries.
type RecordInput struct {
	Kind         string
	Identity     string
	DigestSHA256 string
}

// RawEvidence is one validated raw evidence file reference.
type RawEvidence struct {
	ContractPath string
	OutcomeKey   string
	SHA256       string
	SizeBytes    int64
}

// ArtifactFile is one validated packaged artifact payload file reference.
type ArtifactFile struct {
	ContractPath string
	SHA256       string
	SizeBytes    int64
}

// FileInfo is the uploaded descriptor for one package file.
type FileInfo struct {
	ContractPath string
	SHA256       string
	SizeBytes    int64
}

// Error is a deterministic package validation rejection.
type Error struct {
	Code    string
	Path    string
	Message string
}

func (e *Error) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("%s: %s (%s)", e.Code, e.Message, e.Path)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func validationError(code, path, message string) *Error {
	return &Error{Code: code, Path: path, Message: message}
}

type manifestDoc struct {
	SchemaVersion string                  `json:"schemaVersion"`
	PackageKey    string                  `json:"packageKey"`
	LayoutVersion string                  `json:"layoutVersion"`
	Ownership     json.RawMessage         `json:"ownership"`
	Records       []manifestRecordEntry   `json:"records"`
	Artifacts     []manifestArtifactEntry `json:"artifacts"`
	RawEvidence   []manifestRawEntry      `json:"rawEvidence"`
}

type manifestRecordEntry struct {
	Family       string `json:"family"`
	ContractPath string `json:"contractPath"`
	RecordKey    string `json:"recordKey"`
	IdentityID   string `json:"identityId"`
}

type manifestArtifactEntry struct {
	ContractPath string `json:"contractPath"`
}

type manifestRawEntry struct {
	ContractPath string `json:"contractPath"`
}

var recordFamilyFiles = map[string]string{
	"execution":    "prm.execution-record.json",
	"artifact":     "prm.artifact-record.json",
	"observation":  "prm.observation-record.json",
	"reference":    "prm.reference-record.json",
	"failure":      "prm.failure-record.json",
	"verification": "prm.verification-record.json",
}

var knownFamilies = map[string]struct{}{
	"execution": {}, "artifact": {}, "observation": {}, "reference": {}, "failure": {}, "verification": {},
}

// ManifestRecordPaths returns the manifest's declared normalized record contract paths.
func ManifestRecordPaths(manifestData []byte) ([]string, *Error) {
	if len(manifestData) == 0 || !json.Valid(manifestData) {
		return nil, validationError("invalid_manifest", "prm.record-package.json", "package manifest is missing or not valid JSON")
	}
	var manifest manifestDoc
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return nil, validationError("invalid_manifest", "prm.record-package.json", "package manifest cannot be decoded")
	}
	paths := make([]string, 0, len(manifest.Records))
	for _, entry := range manifest.Records {
		paths = append(paths, entry.ContractPath)
	}
	return paths, nil
}

// Validate validates a package manifest, uploaded file descriptors, and uploaded
// manifest/record contents without re-normalizing or re-verifying records.
func Validate(manifestData []byte, files []FileInfo, objectContents map[string][]byte) (Package, *Error) {
	if len(manifestData) == 0 || !json.Valid(manifestData) {
		return Package{}, validationError("invalid_manifest", "prm.record-package.json", "package manifest is missing or not valid JSON")
	}
	var manifest manifestDoc
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return Package{}, validationError("invalid_manifest", "prm.record-package.json", "package manifest cannot be decoded")
	}
	if strings.TrimSpace(manifest.SchemaVersion) != "1.0" {
		return Package{}, validationError("unsupported_schema_version", "schemaVersion", "manifest schemaVersion must be 1.0")
	}
	if strings.TrimSpace(manifest.LayoutVersion) != "1.0" {
		return Package{}, validationError("unsupported_layout_version", "layoutVersion", "manifest layoutVersion must be 1.0")
	}
	if strings.TrimSpace(manifest.PackageKey) == "" {
		return Package{}, validationError("missing_package_key", "packageKey", "manifest packageKey is required")
	}
	if len(manifest.Records) == 0 {
		return Package{}, validationError("missing_records", "records", "manifest must index at least one normalized record")
	}
	ownershipJSON := "{}"
	if len(manifest.Ownership) > 0 && string(manifest.Ownership) != "null" {
		if !json.Valid(manifest.Ownership) {
			return Package{}, validationError("invalid_manifest", "ownership", "manifest ownership must be a JSON object")
		}
		var ownership map[string]any
		if err := json.Unmarshal(manifest.Ownership, &ownership); err != nil {
			return Package{}, validationError("invalid_manifest", "ownership", "manifest ownership must be a JSON object")
		}
		ownershipJSON = compactJSON(manifest.Ownership)
	}

	// Validate descriptor set: manifest + explicit package files, no duplicates.
	fileByPath := map[string]FileInfo{}
	for _, file := range files {
		path := strings.TrimSpace(file.ContractPath)
		if path == "" {
			return Package{}, validationError("invalid_contract_path", "", "package file contract path is required")
		}
		if !validateSafeContractPath(path) {
			return Package{}, validationError("invalid_contract_path", path, "package file contract path is unsafe")
		}
		if _, exists := fileByPath[path]; exists {
			return Package{}, validationError("duplicate_contract_path", path, "duplicate package file descriptor")
		}
		if err := validateDescriptor(file); err != nil {
			return Package{}, err
		}
		fileByPath[path] = file
	}
	manifestFile, ok := fileByPath["prm.record-package.json"]
	if !ok {
		return Package{}, validationError("missing_manifest_file", "prm.record-package.json", "manifest file descriptor is required")
	}
	if manifestFile.SizeBytes != int64(len(manifestData)) {
		return Package{}, validationError("object_size_mismatch", "prm.record-package.json", "manifest descriptor size does not match uploaded manifest")
	}
	if err := verifyContentObject(objectContents, "prm.record-package.json", manifestData, manifestFile); err != nil {
		return Package{}, err
	}

	expectedPaths := map[string]struct{}{"prm.record-package.json": {}}
	pkg := Package{
		SchemaVersion: manifest.SchemaVersion,
		PackageKey:    manifest.PackageKey,
		LayoutVersion: manifest.LayoutVersion,
		OwnershipJSON: ownershipJSON,
		ManifestJSON:  append([]byte(nil), manifestData...),
		Records:       make([]Record, 0, len(manifest.Records)),
		RawEvidence:   make([]RawEvidence, 0, len(manifest.RawEvidence)),
		ArtifactFiles: make([]ArtifactFile, 0, len(manifest.Artifacts)),
	}

	seenFamilyScopes := map[string]struct{}{}
	seenArtifactIdentities := map[string]struct{}{}
	seenIdentityIDs := map[string]struct{}{}
	seenContractPaths := map[string]struct{}{}
	for i, entry := range manifest.Records {
		family := strings.TrimSpace(entry.Family)
		if _, known := knownFamilies[family]; !known {
			return Package{}, validationError("unknown_family", fmt.Sprintf("records[%d].family", i), "record family is not registered in contract version 1.0")
		}
		contractPath := strings.TrimSpace(entry.ContractPath)
		if !validateSafeContractPath(contractPath) {
			return Package{}, validationError("invalid_contract_path", fmt.Sprintf("records[%d].contractPath", i), "record contract path is unsafe")
		}
		if _, duplicate := seenContractPaths[contractPath]; duplicate {
			return Package{}, validationError("duplicate_contract_path", contractPath, "duplicate record contract path")
		}
		seenContractPaths[contractPath] = struct{}{}
		recordKey := strings.TrimSpace(entry.RecordKey)
		if recordKey == "" {
			return Package{}, validationError("missing_record_key", fmt.Sprintf("records[%d].recordKey", i), "recordKey is required")
		}
		identityID := strings.TrimSpace(entry.IdentityID)
		if identityID == "" {
			return Package{}, validationError("missing_identity", fmt.Sprintf("records[%d].identityId", i), "identityId is required")
		}
		if _, duplicate := seenIdentityIDs[identityID]; duplicate {
			return Package{}, validationError("duplicate_record_identity", contractPath, "duplicate Engine record identity in package")
		}
		seenIdentityIDs[identityID] = struct{}{}
		outcomeKey, pathErr := validateRecordContractPath(family, identityID, contractPath)
		if pathErr != nil {
			return Package{}, pathErr
		}
		if family == "artifact" {
			if _, duplicate := seenArtifactIdentities[identityID]; duplicate {
				return Package{}, validationError("duplicate_artifact_identity", contractPath, "duplicate artifact identity")
			}
			seenArtifactIdentities[identityID] = struct{}{}
		} else {
			scopeKey := family + "\x00" + outcomeKey
			if _, duplicate := seenFamilyScopes[scopeKey]; duplicate {
				return Package{}, validationError("duplicate_family_scope", contractPath, "duplicate record family/outcome scope")
			}
			seenFamilyScopes[scopeKey] = struct{}{}
		}
		file, ok := fileByPath[contractPath]
		if !ok {
			return Package{}, validationError("missing_package_file", contractPath, "record file is indexed by manifest but not uploaded")
		}
		expectedPaths[contractPath] = struct{}{}
		content, ok := objectContents[contractPath]
		if !ok {
			return Package{}, validationError("object_missing", contractPath, "record object bytes are missing")
		}
		if int64(len(content)) != file.SizeBytes {
			return Package{}, validationError("object_size_mismatch", contractPath, "record object size does not match descriptor")
		}
		if err := verifyContentObject(objectContents, contractPath, content, file); err != nil {
			return Package{}, err
		}
		validated, valErr := validateRecordPayload(family, outcomeKey, recordKey, identityID, contractPath, content, file.SHA256)
		if valErr != nil {
			return Package{}, valErr
		}
		validated.Sequence = i
		pkg.Records = append(pkg.Records, validated)
	}
	for i, entry := range manifest.Artifacts {
		contractPath := strings.TrimSpace(entry.ContractPath)
		if !validateSafeContractPath(contractPath) || !strings.HasPrefix(contractPath, "artifacts/files/") {
			return Package{}, validationError("invalid_artifact_path", fmt.Sprintf("artifacts[%d].contractPath", i), "artifact payload path must be a safe file under artifacts/files/")
		}
		if _, duplicate := expectedPaths[contractPath]; duplicate {
			return Package{}, validationError("duplicate_contract_path", contractPath, "duplicate artifact payload contract path")
		}
		expectedPaths[contractPath] = struct{}{}
		file, ok := fileByPath[contractPath]
		if !ok {
			return Package{}, validationError("missing_package_file", contractPath, "artifact payload is indexed by manifest but not uploaded")
		}
		pkg.ArtifactFiles = append(pkg.ArtifactFiles, ArtifactFile{ContractPath: contractPath, SHA256: file.SHA256, SizeBytes: file.SizeBytes})
	}
	for i, entry := range manifest.RawEvidence {
		contractPath := strings.TrimSpace(entry.ContractPath)
		if !validateSafeContractPath(contractPath) {
			return Package{}, validationError("invalid_raw_evidence_path", fmt.Sprintf("rawEvidence[%d].contractPath", i), "raw evidence contract path is unsafe")
		}
		outcomeKey, rawErr := validateRawEvidencePath(contractPath)
		if rawErr != nil {
			return Package{}, rawErr
		}
		if _, duplicate := expectedPaths[contractPath]; duplicate {
			return Package{}, validationError("duplicate_raw_evidence_path", contractPath, "duplicate raw evidence contract path")
		}
		expectedPaths[contractPath] = struct{}{}
		file, ok := fileByPath[contractPath]
		if !ok {
			return Package{}, validationError("missing_package_file", contractPath, "raw evidence file is indexed by manifest but not uploaded")
		}
		pkg.RawEvidence = append(pkg.RawEvidence, RawEvidence{ContractPath: contractPath, OutcomeKey: outcomeKey, SHA256: file.SHA256, SizeBytes: file.SizeBytes})
	}
	for path := range fileByPath {
		if _, expected := expectedPaths[path]; !expected {
			return Package{}, validationError("unexpected_package_file", path, "uploaded package file is not indexed by manifest")
		}
	}
	pkg.RecordCount = len(pkg.Records)
	pkg.RawEvidenceCount = len(pkg.RawEvidence)
	pkg.ArtifactFileCount = len(pkg.ArtifactFiles)
	return pkg, nil
}

func validateDescriptor(file FileInfo) *Error {
	if len(file.SHA256) != 64 || strings.ToLower(file.SHA256) != file.SHA256 {
		return validationError("invalid_sha256", file.ContractPath, "package file sha256 must be 64 lowercase hexadecimal characters")
	}
	for _, ch := range file.SHA256 {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return validationError("invalid_sha256", file.ContractPath, "package file sha256 must be 64 lowercase hexadecimal characters")
		}
	}
	if file.SizeBytes < 0 {
		return validationError("invalid_size", file.ContractPath, "package file size_bytes must not be negative")
	}
	return nil
}

func verifyContentObject(contents map[string][]byte, path string, content []byte, file FileInfo) *Error {
	if contents == nil {
		return validationError("object_missing", path, "package object bytes are missing")
	}
	if int64(len(content)) != file.SizeBytes {
		return validationError("object_size_mismatch", path, "package object size does not match descriptor")
	}
	if sha256Hex(content) != file.SHA256 {
		return validationError("object_digest_mismatch", path, "package object sha256 does not match descriptor")
	}
	return nil
}

func validateRecordContractPath(family, identityID, contractPath string) (string, *Error) {
	fileName, ok := recordFamilyFiles[family]
	if !ok {
		return "", validationError("unknown_family", contractPath, "record family is not registered")
	}
	parts := strings.Split(contractPath, "/")
	if family == "artifact" {
		if len(parts) != 4 || parts[0] != "records" || parts[1] != "artifacts" || parts[2] != identityID || parts[3] != fileName {
			return "", validationError("invalid_record_path", contractPath, "artifact record path must be records/artifacts/<identityId>/prm.artifact-record.json")
		}
		return "", nil
	}
	if len(parts) == 2 && parts[0] == "records" && parts[1] == fileName {
		return "", nil
	}
	if len(parts) == 4 && parts[0] == "records" && parts[1] == "outcomes" && parts[3] == fileName {
		outcomeKey := parts[2]
		if !validOutcomeKey(outcomeKey) {
			return "", validationError("invalid_record_path", contractPath, "outcome key is invalid")
		}
		return outcomeKey, nil
	}
	return "", validationError("invalid_record_path", contractPath, "record path does not match family contract path")
}

func validateRawEvidencePath(contractPath string) (string, *Error) {
	allowed := map[string]struct{}{
		"raw/prm.report.json":                                 {},
		"raw/prm.metadata.json":                               {},
		"raw/artifact-store/prm.artifact-store-manifest.json": {},
		"raw/observed/prm.observed.json":                      {},
		"raw/verification/prm.verification.json":              {},
		"raw/runtime/prm.result.json":                         {},
		"raw/runtime/prm.reference-traversal.json":            {},
		"raw/runtime/prm.occurrence-evidence.json":            {},
		"raw/runtime/prm.integrity-evidence.json":             {},
		"raw/fact/prm.fact-evidence.json":                     {},
	}
	if _, ok := allowed[contractPath]; ok {
		return "", nil
	}
	if strings.HasPrefix(contractPath, "raw/handoff/") && len(contractPath) > len("raw/handoff/") && !strings.HasSuffix(contractPath, "/") {
		return "", nil
	}
	parts := strings.Split(contractPath, "/")
	if len(parts) >= 5 && parts[0] == "raw" && parts[1] == "outcomes" {
		outcomeKey := parts[2]
		if !validOutcomeKey(outcomeKey) {
			return "", validationError("invalid_raw_evidence_path", contractPath, "raw evidence outcome key is invalid")
		}
		relative := strings.Join(parts[3:], "/")
		outcomeAllowed := map[string]struct{}{
			"observed/prm.observed.json":           {},
			"verification/prm.verification.json":   {},
			"runtime/prm.result.json":              {},
			"runtime/prm.reference-traversal.json": {},
			"runtime/prm.occurrence-evidence.json": {},
			"runtime/prm.integrity-evidence.json":  {},
			"fact/prm.fact-evidence.json":          {},
		}
		if _, ok := outcomeAllowed[relative]; ok {
			return outcomeKey, nil
		}
	}
	return "", validationError("invalid_raw_evidence_path", contractPath, "raw evidence path is not in the Engine raw evidence allowlist")
}

func validateSafeContractPath(path string) bool {
	if path == "" || strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") || strings.ContainsRune(path, 0) || strings.Contains(path, "\\") {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

func validOutcomeKey(key string) bool {
	if key == "" || key == "." || key == ".." || key == "parametron-record-package" || strings.Contains(key, "/") || strings.Contains(key, "\\") || strings.ContainsRune(key, 0) {
		return false
	}
	return true
}

func validateRecordPayload(family, outcomeKey, recordKey, identityID, contractPath string, content []byte, fileSHA string) (Record, *Error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(content, &top); err != nil {
		return Record{}, validationError("invalid_record_payload", contractPath, "record payload is not a JSON object")
	}
	var payloadFamily, payloadVersion, payloadRecordKey string
	if err := json.Unmarshal(top["family"], &payloadFamily); err != nil || payloadFamily != family {
		return Record{}, validationError("record_family_mismatch", contractPath, "record payload family does not match manifest")
	}
	if err := json.Unmarshal(top["version"], &payloadVersion); err != nil || payloadVersion != "1.0" {
		return Record{}, validationError("record_version_mismatch", contractPath, "record payload version must be 1.0")
	}
	if err := json.Unmarshal(top["recordKey"], &payloadRecordKey); err != nil || payloadRecordKey != recordKey {
		return Record{}, validationError("record_key_mismatch", contractPath, "record payload recordKey does not match manifest")
	}
	if len(top["identity"]) == 0 {
		return Record{}, validationError("record_identity_mismatch", contractPath, "record payload identity is required")
	}
	var identity map[string]any
	if err := json.Unmarshal(top["identity"], &identity); err != nil {
		return Record{}, validationError("record_identity_mismatch", contractPath, "record payload identity must be an object")
	}
	identityActual, _ := getCI(identity, "ID").(string)
	algorithm, _ := getCI(identity, "Algorithm").(string)
	identityFamily, _ := getCI(identity, "Family").(string)
	identityVersion, _ := getCI(identity, "Version").(string)
	if identityActual == "" || identityActual != identityID {
		return Record{}, validationError("record_identity_mismatch", contractPath, "record payload identity ID does not match manifest")
	}
	if algorithm != "sha256-canonical-json-v1" {
		return Record{}, validationError("record_identity_mismatch", contractPath, "record identity algorithm must be sha256-canonical-json-v1")
	}
	if identityFamily != family || identityVersion != "1.0" {
		return Record{}, validationError("record_identity_mismatch", contractPath, "record identity family/version does not match record payload")
	}

	provenanceJSON := "{}"
	sourceRevisionID, planID, planHash := "", "", ""
	inputs := make([]RecordInput, 0)
	if rawProv := top["provenance"]; len(rawProv) > 0 && string(rawProv) != "null" {
		var prov map[string]any
		if err := json.Unmarshal(rawProv, &prov); err != nil {
			return Record{}, validationError("invalid_record_payload", contractPath, "record provenance must be an object")
		}
		provenanceJSON = compactJSON(rawProv)
		if sr, ok := getCI(prov, "SourceRevision").(map[string]any); ok {
			sourceRevisionID, _ = getCI(sr, "RevisionID").(string)
		}
		if plan, ok := getCI(prov, "Plan").(map[string]any); ok {
			planID, _ = getCI(plan, "PlanID").(string)
			planHash, _ = getCI(plan, "PlanHash").(string)
		}
		if rawInputs, ok := getCI(prov, "Inputs").([]any); ok {
			for _, rawInput := range rawInputs {
				inputMap, ok := rawInput.(map[string]any)
				if !ok {
					continue
				}
				kind, _ := getCI(inputMap, "Kind").(string)
				identity, _ := getCI(inputMap, "Identity").(string)
				digest, _ := getCI(inputMap, "DigestSHA256").(string)
				if kind == "" && identity == "" {
					continue
				}
				inputs = append(inputs, RecordInput{Kind: kind, Identity: identity, DigestSHA256: digest})
			}
		}
	}

	verificationOutcome, failureClass := "", ""
	if family == "verification" {
		if rawVerification := top["verification"]; len(rawVerification) > 0 {
			var verification map[string]any
			if err := json.Unmarshal(rawVerification, &verification); err == nil {
				verificationOutcome, _ = getCI(verification, "outcome").(string)
				failureClass, _ = getCI(verification, "failureClass").(string)
			}
		}
	}
	if family == "failure" {
		if rawFailure := top["failure"]; len(rawFailure) > 0 {
			var failure map[string]any
			if err := json.Unmarshal(rawFailure, &failure); err == nil {
				failureClass, _ = getCI(failure, "class").(string)
			}
		}
	}
	artifactPath, artifactFilename, artifactChecksum := "", "", ""
	if family == "artifact" {
		if rawArtifact := top["artifact"]; len(rawArtifact) > 0 {
			var artifact map[string]any
			if err := json.Unmarshal(rawArtifact, &artifact); err == nil {
				artifactPath, _ = getCI(artifact, "path").(string)
				artifactFilename, _ = getCI(artifact, "filename").(string)
				artifactChecksum, _ = getCI(artifact, "checksumSha256").(string)
			}
		}
	}

	kindSet := map[string]struct{}{}
	identitySet := map[string]struct{}{}
	for _, input := range inputs {
		if input.Kind != "" {
			kindSet[input.Kind] = struct{}{}
		}
		if input.Identity != "" {
			identitySet[input.Identity] = struct{}{}
		}
	}
	record := Record{
		Family: family, OutcomeKey: outcomeKey, RecordKey: recordKey, IdentityID: identityID,
		IdentityAlgorithm: algorithm, ContractPath: contractPath, PayloadJSON: string(content),
		PayloadSHA256: fileSHA, ProvenanceJSON: provenanceJSON,
		SourceRevisionID: sourceRevisionID, PlanID: planID, PlanHash: planHash,
		InputKinds: sortedSet(kindSet), InputIdentities: sortedSet(identitySet), Inputs: inputs,
		VerificationOutcome: verificationOutcome, FailureClass: failureClass,
		ArtifactPath: artifactPath, ArtifactFilename: artifactFilename, ArtifactChecksum: artifactChecksum,
	}
	return record, nil
}

func sortedSet(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func getCI(m map[string]any, key string) any {
	if m == nil {
		return nil
	}
	if value, ok := m[key]; ok {
		return value
	}
	for candidate, value := range m {
		if strings.EqualFold(candidate, key) {
			return value
		}
	}
	return nil
}

func compactJSON(raw []byte) string {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "{}"
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

func sha256Hex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
