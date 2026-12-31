package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/model"
)

const maxLogTailBytes = 4096

var errWorkspacePath = errors.New("invalid workspace path")

// EngineExecutor materializes a job workspace, invokes the Engine CLI
// one-shot, collects declared outputs, and uploads artifacts.
type EngineExecutor struct {
	EngineBin string
	Client    *Client
	JobUser   *jobUser
}

type engineReport struct {
	Status    string                 `json:"status"`
	Artifacts []engineReportArtifact `json:"artifacts"`
}

type engineReportArtifact struct {
	ProductID      string `json:"productId"`
	Type           string `json:"type"`
	Filename       string `json:"filename"`
	Path           string `json:"path"`
	ChecksumSHA256 string `json:"checksumSHA256"`
	SizeBytes      int64  `json:"sizeBytes"`
}

type collectedArtifact struct {
	Name        string
	ContentType string
	Source      UploadFileSource
}

func failureCompletion(exitCode int, code, message, logTail string) Completion {
	return Completion{
		Status:   "failed",
		ExitCode: exitCode,
		Failure:  &Failure{Code: code, Message: message, LogTail: logTail},
	}
}

// RunJob executes one job and returns the completion payload for PDM. Local
// failures are classified as explicit failure completions rather than returned
// as transport errors.
func (e *EngineExecutor) RunJob(ctx context.Context, job *PickedJob, workDir string, timeout time.Duration) Completion {
	if job == nil {
		return failureCompletion(1, "invalid_job", "job is required", "")
	}
	if timeout <= 0 {
		timeout = DefaultJobTimeout
	}
	jobsDir := filepath.Join(workDir, "jobs")
	jobDir := filepath.Join(jobsDir, strconv.FormatInt(job.ID, 10))
	workspace := filepath.Join(jobDir, "workspace")
	outputDir := filepath.Join(jobDir, "output")
	tempDir := filepath.Join(jobDir, genericTempDirName)
	homeDir := filepath.Join(jobDir, genericHomeDirName)
	if err := os.RemoveAll(jobDir); err != nil {
		return failureCompletion(1, "workspace_prepare_failed", "failed to clean job directory", "")
	}
	defer func() { _ = os.RemoveAll(jobDir) }()
	dirPerm := os.FileMode(0o755)
	if e.JobUser != nil {
		dirPerm = 0o750
	}
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		return failureCompletion(1, "workspace_prepare_failed", "failed to create jobs directory", "")
	}
	if e.JobUser != nil {
		if err := os.Chmod(jobsDir, 0o711); err != nil {
			return failureCompletion(1, "workspace_prepare_failed", "failed to set jobs directory permissions", "")
		}
	}
	for _, dir := range []string{workspace, outputDir, tempDir, homeDir} {
		if err := os.MkdirAll(dir, dirPerm); err != nil {
			return failureCompletion(1, "workspace_prepare_failed", "failed to create job directory", "")
		}
	}

	client := e.Client
	if client == nil {
		client = &Client{}
	}
	if err := materializeWorkspace(ctx, client, workspace, job.Workspace.Files); err != nil {
		code := "workspace_materialization_failed"
		if errors.Is(err, errWorkspacePath) {
			code = "invalid_workspace_path"
		}
		return failureCompletion(1, code, err.Error(), "")
	}
	if e.JobUser != nil {
		_ = os.Chmod(jobDir, 0o750)
		if err := chownTree(jobDir, e.JobUser); err != nil {
			return failureCompletion(1, "workspace_prepare_failed", "failed to set job directory owner", "")
		}
	}

	entryPath := filepath.Join(workspace, "prm.project.json")
	command := exec.Command(e.EngineBin, "--project", entryPath, "--out", outputDir)
	command.Dir = workspace
	command.Env = buildEngineEnvironment(homeDir, tempDir)
	prepareProcessGroupForUser(command, e.JobUser)
	var logBuffer bytes.Buffer
	command.Stdout = &logBuffer
	command.Stderr = &logBuffer

	if err := command.Start(); err != nil {
		return failureCompletion(-1, "engine_start_failed", "failed to start engine process", "")
	}
	jobCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	waitCh := make(chan error, 1)
	go func() { waitCh <- command.Wait() }()

	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-jobCtx.Done():
		killProcessGroup(command)
		waitErr = <-waitCh
		exitCode := exitCodeFromWait(waitErr)
		logTail := tailLog(logBuffer.Bytes())
		if errors.Is(ctx.Err(), context.Canceled) {
			return Completion{
				Status:   "canceled",
				ExitCode: exitCode,
				Failure:  &Failure{Code: "job_canceled", Message: "job canceled", LogTail: logTail},
			}
		}
		return failureCompletion(exitCode, "job_timeout", "job exceeded timeout", logTail)
	}

	exitCode := exitCodeFromWait(waitErr)
	if waitErr != nil || exitCode != 0 {
		return failureCompletion(exitCode, "engine_exit_nonzero", fmt.Sprintf("engine exited with code %d", exitCode), tailLog(logBuffer.Bytes()))
	}

	reportPath, runRoot, err := findReport(outputDir, workspace)
	if err != nil {
		return failureCompletion(0, "invalid_engine_output", err.Error(), tailLog(logBuffer.Bytes()))
	}
	reportFile, err := os.Open(reportPath)
	if err != nil {
		return failureCompletion(0, "invalid_engine_output", "engine report could not be read", tailLog(logBuffer.Bytes()))
	}
	var report engineReport
	decoder := json.NewDecoder(reportFile)
	decodeErr := decoder.Decode(&report)
	if decodeErr == nil {
		var extra json.RawMessage
		if trailingErr := decoder.Decode(&extra); !errors.Is(trailingErr, io.EOF) {
			decodeErr = errors.New("trailing report data")
		}
	}
	closeErr := reportFile.Close()
	if decodeErr != nil || closeErr != nil {
		return failureCompletion(0, "invalid_engine_output", "engine report is not valid JSON", tailLog(logBuffer.Bytes()))
	}
	if report.Status != "success" {
		return failureCompletion(0, "invalid_engine_output", "engine report status is not success", tailLog(logBuffer.Bytes()))
	}
	recordPath := filepath.Join(runRoot, "parametron-record-package", "prm.record-package.json")
	recordData, err := os.ReadFile(recordPath)
	if err != nil || !json.Valid(recordData) {
		return failureCompletion(0, "invalid_engine_output", "record package manifest is missing or invalid", tailLog(logBuffer.Bytes()))
	}

	artifacts, failure := collectArtifacts(runRoot, reportPath, report.Artifacts)
	if failure != nil {
		failure.Failure.LogTail = tailLog(logBuffer.Bytes())
		return *failure
	}

	descriptors := make([]ArtifactDescriptor, 0, len(artifacts))
	for _, artifact := range artifacts {
		target, err := client.CreateArtifactUploadTarget(ctx, job.ID, job.JobToken, artifact.Source.SHA256, artifact.Source.SizeBytes)
		if err != nil {
			return failureCompletion(0, "artifact_upload_failed", "artifact upload target failed for "+artifact.Name, tailLog(logBuffer.Bytes()))
		}
		if !target.AlreadyPresent {
			if err := client.UploadFile(ctx, target.UploadURL, artifact.Source); err != nil {
				return failureCompletion(0, "artifact_upload_failed", "artifact upload failed for "+artifact.Name, tailLog(logBuffer.Bytes()))
			}
		}
		descriptors = append(descriptors, ArtifactDescriptor{
			Name:        artifact.Name,
			ContentType: artifact.ContentType,
			SizeBytes:   artifact.Source.SizeBytes,
			SHA256:      artifact.Source.SHA256,
		})
	}
	packageUpload, packageFailure := uploadRecordPackage(ctx, client, job, runRoot, recordData)
	if packageFailure != nil {
		packageFailure.Failure.LogTail = tailLog(logBuffer.Bytes())
		return *packageFailure
	}

	return Completion{
		Status:           "passed",
		ExitCode:         0,
		NormalizedRecord: json.RawMessage(recordData),
		Artifacts:        descriptors,
		RecordPackage:    packageUpload,
	}
}

type recordPackageManifestRefs struct {
	Records []struct {
		ContractPath string `json:"contractPath"`
	} `json:"records"`
	Artifacts []struct {
		ContractPath string `json:"contractPath"`
	} `json:"artifacts"`
	RawEvidence []struct {
		ContractPath string `json:"contractPath"`
	} `json:"rawEvidence"`
}

func uploadRecordPackage(ctx context.Context, client *Client, job *PickedJob, runRoot string, manifestData []byte) (*model.RecordPackageUpload, *Completion) {
	var manifest recordPackageManifestRefs
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		failure := failureCompletion(0, "invalid_engine_output", "record package manifest is not valid JSON", "")
		return nil, &failure
	}
	packageRoot := filepath.Join(runRoot, "parametron-record-package")
	type packageUploadItem struct {
		path   string
		source UploadFileSource
	}
	items := make([]packageUploadItem, 0, 1+len(manifest.Records)+len(manifest.Artifacts)+len(manifest.RawEvidence))
	manifestPath := filepath.Join(packageRoot, "prm.record-package.json")
	manifestSource, err := PrepareUploadFile(manifestPath)
	if err != nil {
		failure := failureCompletion(0, "invalid_engine_output", "record package file is missing: prm.record-package.json", "")
		return nil, &failure
	}
	items = append(items, packageUploadItem{path: "prm.record-package.json", source: manifestSource})
	paths := make([]string, 0, len(manifest.Records)+len(manifest.Artifacts)+len(manifest.RawEvidence))
	for _, entry := range manifest.Records {
		paths = append(paths, entry.ContractPath)
	}
	for _, entry := range manifest.Artifacts {
		paths = append(paths, entry.ContractPath)
	}
	for _, entry := range manifest.RawEvidence {
		paths = append(paths, entry.ContractPath)
	}
	for _, contractPath := range paths {
		resolved, err := resolveWithinPackageRoot(packageRoot, contractPath)
		if err != nil {
			failure := failureCompletion(0, "invalid_engine_output", "record package contract path is invalid: "+contractPath, "")
			return nil, &failure
		}
		source, err := PrepareUploadFile(resolved)
		if err != nil {
			failure := failureCompletion(0, "invalid_engine_output", "record package file is missing: "+contractPath, "")
			return nil, &failure
		}
		items = append(items, packageUploadItem{path: contractPath, source: source})
	}
	upload := &model.RecordPackageUpload{Files: make([]model.RecordPackageFileRef, 0, len(items)-1)}
	for index, item := range items {
		target, err := client.CreateArtifactUploadTarget(ctx, job.ID, job.JobToken, item.source.SHA256, item.source.SizeBytes)
		if err != nil {
			failure := failureCompletion(0, "record_package_upload_failed", "record package upload target failed for "+item.path, "")
			return nil, &failure
		}
		if !target.AlreadyPresent {
			if err := client.UploadFile(ctx, target.UploadURL, item.source); err != nil {
				failure := failureCompletion(0, "record_package_upload_failed", "record package upload failed for "+item.path, "")
				return nil, &failure
			}
		}
		ref := model.RecordPackageFileRef{ContractPath: item.path, SHA256: item.source.SHA256, SizeBytes: item.source.SizeBytes}
		if index == 0 {
			upload.Manifest = ref
		} else {
			upload.Files = append(upload.Files, ref)
		}
	}
	return upload, nil
}

func resolveWithinPackageRoot(packageRoot, contractPath string) (string, error) {
	if filepath.IsAbs(contractPath) || strings.ContainsRune(contractPath, 0) || strings.Contains(contractPath, "\\") {
		return "", errors.New("invalid package contract path")
	}
	cleaned := filepath.Clean(filepath.FromSlash(contractPath))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", errors.New("invalid package contract path")
	}
	destination := filepath.Join(packageRoot, cleaned)
	relative, err := filepath.Rel(packageRoot, destination)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("invalid package contract path")
	}
	return destination, nil
}

func materializeWorkspace(ctx context.Context, client *Client, workspace string, files []WorkspaceFile) error {
	for _, file := range files {
		if err := model.ValidateRepoPath(file.Path); err != nil {
			return fmt.Errorf("%w: %s", errWorkspacePath, file.Path)
		}
		destination := filepath.Join(workspace, filepath.FromSlash(file.Path))
		relative, err := filepath.Rel(workspace, destination)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("%w: %s", errWorkspacePath, file.Path)
		}
		if err := client.DownloadFileToFile(ctx, file.DownloadURL, destination, file.SHA256, file.SizeBytes); err != nil {
			return fmt.Errorf("download %s failed: %w", file.Path, err)
		}
	}
	return nil
}

func findReport(roots ...string) (string, string, error) {
	matches := make([]string, 0)
	seen := make(map[string]struct{})
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if entry.IsDir() {
				if entry.Name() == "parametron-record-package" {
					return fs.SkipDir
				}
				return nil
			}
			if entry.Name() != "prm.report.json" {
				return nil
			}
			if _, ok := seen[path]; ok {
				return nil
			}
			seen[path] = struct{}{}
			matches = append(matches, path)
			return nil
		})
	}
	sort.Strings(matches)
	switch len(matches) {
	case 0:
		return "", "", errors.New("prm.report.json was not produced")
	case 1:
		return matches[0], filepath.Dir(matches[0]), nil
	default:
		return "", "", errors.New("multiple prm.report.json files were produced")
	}
}

func collectArtifacts(runRoot, reportPath string, entries []engineReportArtifact) ([]collectedArtifact, *Completion) {
	byName := make(map[string]collectedArtifact)
	reportSource, err := PrepareUploadFile(reportPath)
	if err != nil {
		failure := failureCompletion(0, "invalid_engine_output", "engine report could not be read", "")
		return nil, &failure
	}
	byName["prm.report.json"] = collectedArtifact{
		Name:        "prm.report.json",
		ContentType: "application/json",
		Source:      reportSource,
	}
	seenPaths := make(map[string]struct{})
	for _, entry := range entries {
		if strings.TrimSpace(entry.Path) == "" {
			failure := failureCompletion(0, "artifact_invalid", "artifact path is empty", "")
			return nil, &failure
		}
		if _, ok := seenPaths[entry.Path]; ok {
			continue
		}
		seenPaths[entry.Path] = struct{}{}
		resolved, err := resolveWithinRunRoot(runRoot, entry.Path)
		if err != nil {
			failure := failureCompletion(0, "artifact_invalid", "declared artifact path is outside run root", "")
			return nil, &failure
		}
		source, err := PrepareUploadFile(resolved)
		if err != nil {
			failure := failureCompletion(0, "artifact_missing", "declared artifact is missing: "+entry.Path, "")
			return nil, &failure
		}
		if entry.ChecksumSHA256 != "" && !strings.EqualFold(entry.ChecksumSHA256, source.SHA256) {
			failure := failureCompletion(0, "artifact_checksum_mismatch", "artifact checksum does not match report: "+entry.Path, "")
			return nil, &failure
		}
		if entry.SizeBytes > 0 && entry.SizeBytes != source.SizeBytes {
			failure := failureCompletion(0, "artifact_size_mismatch", "artifact size does not match report: "+entry.Path, "")
			return nil, &failure
		}
		byName[entry.Path] = collectedArtifact{
			Name:        entry.Path,
			ContentType: contentTypeFor(entry.Type),
			Source:      source,
		}
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	artifacts := make([]collectedArtifact, 0, len(names))
	for _, name := range names {
		artifacts = append(artifacts, byName[name])
	}
	return artifacts, nil
}

func resolveWithinRunRoot(runRoot, relativePath string) (string, error) {
	if filepath.IsAbs(relativePath) || strings.ContainsRune(relativePath, 0) {
		return "", errors.New("artifact path must be relative")
	}
	cleaned := filepath.Clean(filepath.FromSlash(relativePath))
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", errors.New("artifact path escapes run root")
	}
	fullPath := filepath.Join(runRoot, cleaned)
	rel, err := filepath.Rel(runRoot, fullPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("artifact path escapes run root")
	}
	return fullPath, nil
}

func contentTypeFor(artifactType string) string {
	switch artifactType {
	case "step":
		return "model/step"
	case "csv":
		return "text/csv"
	case "json":
		return "application/json"
	case "pdf":
		return "application/pdf"
	default:
		return "application/octet-stream"
	}
}

func exitCodeFromWait(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

func tailLog(data []byte) string {
	if len(data) <= maxLogTailBytes {
		return string(data)
	}
	return string(data[len(data)-maxLogTailBytes:])
}
