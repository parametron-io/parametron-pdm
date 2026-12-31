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
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/model"
)

const (
	maxLogTailBytes     = 4096
	jobProcessWaitDelay = 200 * time.Millisecond
)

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
	if e.JobUser != nil {
		if err := enableChildSubreaper(); err != nil {
			return failureCompletion(1, "job_process_cleanup_failed", "failed to enable child subreaper", "")
		}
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
	jobRoot, err := os.OpenRoot(jobDir)
	if err != nil {
		return failureCompletion(1, "workspace_prepare_failed", "failed to open job directory root", "")
	}
	defer jobRoot.Close()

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
	if e.JobUser != nil {
		// A setsid descendant can keep inherited stdout/stderr pipes open after
		// the Engine process exits. Bound that wait so tree cleanup can run
		// and kill the descendant before results are read.
		command.WaitDelay = jobProcessWaitDelay
	}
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
	interrupted := false
	select {
	case waitErr = <-waitCh:
	case <-jobCtx.Done():
		killProcessGroup(command)
		waitErr = <-waitCh
		interrupted = true
	}
	exitCode := exitCodeFromWait(waitErr)
	logTail := tailLog(logBuffer.Bytes())
	if cleanupErr := jobProcessCleanupFunc(e.JobUser); cleanupErr != nil {
		return failureCompletion(exitCode, "job_process_cleanup_failed", "job processes remained after cleanup timeout", logTail)
	}
	if interrupted {
		if errors.Is(ctx.Err(), context.Canceled) {
			return Completion{
				Status:   "canceled",
				ExitCode: exitCode,
				Failure:  &Failure{Code: "job_canceled", Message: "job canceled", LogTail: logTail},
			}
		}
		return failureCompletion(exitCode, "job_timeout", "job exceeded timeout", logTail)
	}

	if (waitErr != nil && !errors.Is(waitErr, exec.ErrWaitDelay)) || exitCode != 0 {
		return failureCompletion(exitCode, "engine_exit_nonzero", fmt.Sprintf("engine exited with code %d", exitCode), logTail)
	}

	reportRel, runRootRel, err := findReportInRoot(jobRoot, "output", "workspace")
	if err != nil {
		return failureCompletion(0, "invalid_engine_output", err.Error(), tailLog(logBuffer.Bytes()))
	}
	reportFile, err := openJobFile(jobRoot, filepath.FromSlash(reportRel))
	if err != nil {
		return failureCompletion(0, "invalid_engine_output", "engine report could not be read", tailLog(logBuffer.Bytes()))
	}
	reportInfo, statErr := reportFile.Stat()
	if statErr != nil || !reportInfo.Mode().IsRegular() {
		_ = reportFile.Close()
		return failureCompletion(0, "invalid_engine_output", "engine report is not a regular file", tailLog(logBuffer.Bytes()))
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
	recordRel := path.Join(runRootRel, "parametron-record-package", "prm.record-package.json")
	recordData, err := readRegularFileInRoot(jobRoot, recordRel)
	if err != nil || !json.Valid(recordData) {
		return failureCompletion(0, "invalid_engine_output", "record package manifest is missing or invalid", tailLog(logBuffer.Bytes()))
	}

	artifacts, failure := collectArtifactsInRoot(jobRoot, runRootRel, reportRel, report.Artifacts)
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
	packageUpload, packageFailure := uploadRecordPackageInRoot(ctx, client, job, jobRoot, runRootRel, recordData)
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

func readRegularFileInRoot(root *os.Root, relSlash string) ([]byte, error) {
	file, err := openJobFile(root, filepath.FromSlash(relSlash))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return io.ReadAll(file)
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

func uploadRecordPackageInRoot(ctx context.Context, client *Client, job *PickedJob, jobRoot *os.Root, runRootRel string, manifestData []byte) (*model.RecordPackageUpload, *Completion) {
	var manifest recordPackageManifestRefs
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		failure := failureCompletion(0, "invalid_engine_output", "record package manifest is not valid JSON", "")
		return nil, &failure
	}
	packageRootRel := path.Join(runRootRel, "parametron-record-package")
	type packageUploadItem struct {
		path   string
		source UploadFileSource
	}
	items := make([]packageUploadItem, 0, 1+len(manifest.Records)+len(manifest.Artifacts)+len(manifest.RawEvidence))
	manifestRel := path.Join(packageRootRel, "prm.record-package.json")
	manifestSource, err := PrepareUploadFileInRoot(jobRoot, filepath.FromSlash(manifestRel))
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
		relSlash, err := resolveWithinPackageRootRel(packageRootRel, contractPath)
		if err != nil {
			failure := failureCompletion(0, "invalid_engine_output", "record package contract path is invalid: "+contractPath, "")
			return nil, &failure
		}
		source, err := PrepareUploadFileInRoot(jobRoot, filepath.FromSlash(relSlash))
		if err != nil {
			failure := failureCompletion(0, "invalid_engine_output", "record package file is missing or invalid: "+contractPath, "")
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

func resolveWithinPackageRootRel(packageRootRel, contractPath string) (string, error) {
	if strings.HasPrefix(contractPath, "/") || strings.ContainsRune(contractPath, 0) || strings.Contains(contractPath, "\\") {
		return "", errors.New("invalid package contract path")
	}
	cleaned := path.Clean(contractPath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", errors.New("invalid package contract path")
	}
	return path.Join(packageRootRel, cleaned), nil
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

func findReportInRoot(jobRoot *os.Root, subRoots ...string) (string, string, error) {
	matches := make([]string, 0)
	seen := make(map[string]struct{})
	fsys := jobRoot.FS()
	for _, sub := range subRoots {
		cleaned := path.Clean(sub)
		if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "..") || strings.HasPrefix(cleaned, "/") {
			continue
		}
		_ = fs.WalkDir(fsys, cleaned, func(relPath string, entry fs.DirEntry, walkErr error) error {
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
			if _, ok := seen[relPath]; ok {
				return nil
			}
			seen[relPath] = struct{}{}
			matches = append(matches, relPath)
			return nil
		})
	}
	sort.Strings(matches)
	switch len(matches) {
	case 0:
		return "", "", errors.New("prm.report.json was not produced")
	case 1:
		return matches[0], path.Dir(matches[0]), nil
	default:
		return "", "", errors.New("multiple prm.report.json files were produced")
	}
}

func collectArtifactsInRoot(jobRoot *os.Root, runRootRel, reportRel string, entries []engineReportArtifact) ([]collectedArtifact, *Completion) {
	byName := make(map[string]collectedArtifact)
	reportSource, err := PrepareUploadFileInRoot(jobRoot, filepath.FromSlash(reportRel))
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
		relSlash, err := resolveWithinRunRootRel(runRootRel, entry.Path)
		if err != nil {
			failure := failureCompletion(0, "artifact_invalid", "declared artifact path is outside run root", "")
			return nil, &failure
		}
		source, err := PrepareUploadFileInRoot(jobRoot, filepath.FromSlash(relSlash))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				failure := failureCompletion(0, "artifact_missing", "declared artifact is missing: "+entry.Path, "")
				return nil, &failure
			}
			failure := failureCompletion(0, "artifact_invalid", "declared artifact is invalid or escapes job directory: "+entry.Path, "")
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

func resolveWithinRunRootRel(runRootRel, relativePath string) (string, error) {
	if strings.HasPrefix(relativePath, "/") || strings.ContainsRune(relativePath, 0) || strings.Contains(relativePath, "\\") {
		return "", errors.New("artifact path must be relative")
	}
	cleaned := path.Clean(relativePath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", errors.New("artifact path escapes run root")
	}
	return path.Join(runRootRel, cleaned), nil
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
	if errors.Is(err, exec.ErrWaitDelay) {
		return 0
	}
	return -1
}

func tailLog(data []byte) string {
	if len(data) <= maxLogTailBytes {
		return string(data)
	}
	return string(data[len(data)-maxLogTailBytes:])
}
