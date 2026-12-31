package runner

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"parametron/internal/pdm/model"
)

const (
	maxCapturedLogBytes  = 64 * 1024
	maxJobArtifacts      = 100
	maxJobArtifactBytes  = 64 * 1024 * 1024
	defaultShellExec     = "/bin/sh"
	defaultContainerExec = "docker"
	genericTempDirName   = "tmp"
	genericHomeDirName   = "home"
)

var (
	errInvalidWorkingDirectory = errors.New("invalid working directory")
	errWorkingDirectoryMissing = errors.New("working directory does not exist")
	errInvalidArtifactPattern  = errors.New("invalid artifact pattern")
)

type boundedLogBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func newBoundedLogBuffer(limit int) *boundedLogBuffer {
	if limit <= 0 {
		limit = maxCapturedLogBytes
	}
	return &boundedLogBuffer{limit: limit}
}

func (b *boundedLogBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, data...)
	if len(b.buf) > b.limit {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.limit:]...)
	}
	return len(data), nil
}

func (b *boundedLogBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf...)
}

func (b *boundedLogBuffer) tail() string {
	return tailLog(b.Bytes())
}

type genericWorkspace struct {
	JobDir    string
	Workspace string
	TempDir   string
	HomeDir   string
	cleanup   func()
}

func prepareGenericWorkspace(ctx context.Context, client *Client, job *PickedJob, workDir string) (*genericWorkspace, *Completion) {
	return prepareGenericWorkspaceForUser(ctx, client, job, workDir, nil)
}

func prepareGenericWorkspaceForUser(ctx context.Context, client *Client, job *PickedJob, workDir string, user *jobUser) (*genericWorkspace, *Completion) {
	if job == nil {
		failure := failureCompletion(1, "invalid_job", "job is required", "")
		return nil, &failure
	}
	if strings.TrimSpace(workDir) == "" {
		failure := failureCompletion(1, "workspace_prepare_failed", "runner work directory is not configured", "")
		return nil, &failure
	}
	jobsDir := filepath.Join(workDir, "jobs")
	jobDir := filepath.Join(jobsDir, strconv.FormatInt(job.ID, 10))
	workspace := filepath.Join(jobDir, "workspace")
	tempDir := filepath.Join(jobDir, genericTempDirName)
	homeDir := filepath.Join(jobDir, genericHomeDirName)
	if err := os.RemoveAll(jobDir); err != nil {
		failure := failureCompletion(1, "workspace_prepare_failed", "failed to clean job directory", "")
		return nil, &failure
	}
	dirPerm := os.FileMode(0o755)
	if user != nil {
		dirPerm = 0o750
	}
	if err := os.MkdirAll(jobsDir, 0o755); err != nil {
		failure := failureCompletion(1, "workspace_prepare_failed", "failed to create jobs directory", "")
		return nil, &failure
	}
	if user != nil {
		if err := os.Chmod(jobsDir, 0o711); err != nil {
			failure := failureCompletion(1, "workspace_prepare_failed", "failed to set jobs directory permissions", "")
			return nil, &failure
		}
	}
	for _, dir := range []string{workspace, tempDir, homeDir} {
		if err := os.MkdirAll(dir, dirPerm); err != nil {
			_ = os.RemoveAll(jobDir)
			failure := failureCompletion(1, "workspace_prepare_failed", "failed to create job directories", "")
			return nil, &failure
		}
	}
	if client == nil {
		client = &Client{}
	}
	if err := materializeWorkspace(ctx, client, workspace, job.Workspace.Files); err != nil {
		_ = os.RemoveAll(jobDir)
		code := "workspace_materialization_failed"
		if errors.Is(err, errWorkspacePath) {
			code = "invalid_workspace_path"
		}
		failure := failureCompletion(1, code, err.Error(), "")
		return nil, &failure
	}
	if user != nil {
		_ = os.Chmod(jobDir, 0o750)
		if err := chownTree(jobDir, user); err != nil {
			_ = os.RemoveAll(jobDir)
			failure := failureCompletion(1, "workspace_prepare_failed", "failed to set job directory owner", "")
			return nil, &failure
		}
	}
	return &genericWorkspace{
		JobDir: jobDir, Workspace: workspace, TempDir: tempDir, HomeDir: homeDir,
		cleanup: func() { _ = os.RemoveAll(jobDir) },
	}, nil
}

func resolveWorkingDirectory(workspace, requested string) (string, string, error) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		requested = "."
	}
	if strings.HasPrefix(requested, "/") || strings.Contains(requested, "\\") || strings.ContainsRune(requested, 0) {
		return "", "", errInvalidWorkingDirectory
	}
	cleaned := filepath.Clean(filepath.FromSlash(requested))
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", "", errInvalidWorkingDirectory
	}
	full := filepath.Join(workspace, cleaned)
	relative, err := filepath.Rel(workspace, full)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", "", errInvalidWorkingDirectory
	}
	info, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", errWorkingDirectoryMissing
		}
		return "", "", errInvalidWorkingDirectory
	}
	if !info.IsDir() {
		return "", "", errInvalidWorkingDirectory
	}
	relSlash := filepath.ToSlash(relative)
	if relSlash == "" {
		relSlash = "."
	}
	return full, relSlash, nil
}

func isReservedEnvironmentKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	return upper == "PATH" || upper == "HOME" || upper == "TMPDIR" || upper == "LANG" ||
		strings.HasPrefix(upper, "PDM_") || strings.HasPrefix(upper, "PARAMETRON_")
}

func buildShellEnvironment(ws *genericWorkspace, declared map[string]string) []string {
	pathValue := os.Getenv("PATH")
	if strings.TrimSpace(pathValue) == "" {
		pathValue = "/usr/local/bin:/usr/bin:/bin"
	}
	environment := map[string]string{
		"PATH":   pathValue,
		"HOME":   ws.HomeDir,
		"TMPDIR": ws.TempDir,
		"LANG":   "C.UTF-8",
	}
	for key, value := range declared {
		if isReservedEnvironmentKey(key) {
			continue
		}
		environment[key] = value
	}
	keys := make([]string, 0, len(environment))
	for key := range environment {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+environment[key])
	}
	return out
}

func executeBoundedCommand(ctx context.Context, command *exec.Cmd, timeout time.Duration) (int, string, string, error) {
	return executeBoundedCommandForUser(ctx, command, timeout, nil)
}

func executeBoundedCommandForUser(ctx context.Context, command *exec.Cmd, timeout time.Duration, user *jobUser) (int, string, string, error) {
	return executeBoundedCommandWithMarker(ctx, command, timeout, user, "")
}

func executeBoundedCommandWithMarker(ctx context.Context, command *exec.Cmd, timeout time.Duration, user *jobUser, marker string) (int, string, string, error) {
	if timeout <= 0 {
		timeout = DefaultJobTimeout
	}
	logCapture := newBoundedLogBuffer(maxCapturedLogBytes)
	command.Stdout = logCapture
	command.Stderr = logCapture
	prepareProcessGroupForUser(command, user)
	if err := command.Start(); err != nil {
		return -1, "start_failed", "", err
	}
	cleanup := func() { cleanupJobProcesses(user, marker) }
	defer cleanup()
	waitCh := make(chan error, 1)
	go func() { waitCh <- command.Wait() }()
	jobCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case waitErr := <-waitCh:
		cleanup()
		exitCode := exitCodeFromWait(waitErr)
		if waitErr == nil || errors.Is(waitErr, exec.ErrWaitDelay) {
			return 0, "exited", logCapture.tail(), nil
		}
		return exitCode, "exited", logCapture.tail(), nil
	case <-jobCtx.Done():
		killProcessGroup(command)
		waitErr := <-waitCh
		cleanup()
		exitCode := exitCodeFromWait(waitErr)
		if errors.Is(ctx.Err(), context.Canceled) {
			return exitCode, "canceled", logCapture.tail(), nil
		}
		return exitCode, "timeout", logCapture.tail(), nil
	}
}

func effectiveJobTimeout(configured time.Duration, definition model.JobDefinition) time.Duration {
	timeout := configured
	if timeout <= 0 {
		timeout = DefaultJobTimeout
	}
	if definition.TimeoutSeconds > 0 {
		definitionTimeout := time.Duration(definition.TimeoutSeconds) * time.Second
		if definitionTimeout < timeout {
			timeout = definitionTimeout
		}
	}
	return timeout
}

func classifyGenericProcessOutcome(executorName string, exitCode int, outcome, logTail string) *Completion {
	switch outcome {
	case "canceled":
		return &Completion{
			Status: "canceled", ExitCode: exitCode,
			Failure: &Failure{Code: "job_canceled", Message: "job canceled", LogTail: logTail},
		}
	case "timeout":
		failure := failureCompletion(exitCode, "job_timeout", "job exceeded timeout", logTail)
		return &failure
	case "start_failed":
		failure := failureCompletion(-1, executorName+"_start_failed", "failed to start "+executorName+" process", logTail)
		return &failure
	}
	if exitCode != 0 {
		failure := failureCompletion(exitCode, executorName+"_exit_nonzero", executorName+" exited with code "+strconv.Itoa(exitCode), logTail)
		return &failure
	}
	return nil
}

func hasGlobMeta(pattern string) bool {
	return strings.ContainsAny(pattern, "*?[")
}

func collectJobArtifactsInRoot(jobRoot *os.Root, wsRel string, patterns []string) ([]collectedArtifact, *Completion) {
	if len(patterns) == 0 {
		return []collectedArtifact{}, nil
	}
	byName := map[string]collectedArtifact{}
	wsPrefix := strings.TrimSuffix(path.Clean(wsRel), "/") + "/"
	for _, pattern := range patterns {
		trimmed := strings.TrimSpace(pattern)
		if trimmed == "" || strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "\\") || strings.ContainsRune(trimmed, 0) {
			failure := failureCompletion(0, "artifact_invalid", "artifact pattern is invalid: "+pattern, "")
			return nil, &failure
		}
		cleaned := path.Clean(trimmed)
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			failure := failureCompletion(0, "artifact_invalid", "artifact pattern escapes the workspace: "+pattern, "")
			return nil, &failure
		}
		fullPattern := path.Join(wsRel, cleaned)
		var matches []string
		if hasGlobMeta(cleaned) {
			var err error
			matches, err = fs.Glob(jobRoot.FS(), fullPattern)
			if err != nil {
				failure := failureCompletion(0, "artifact_invalid", "artifact pattern is invalid: "+pattern, "")
				return nil, &failure
			}
			if len(matches) == 0 {
				failure := failureCompletion(0, "artifact_missing", "declared artifact pattern matched no files: "+pattern, "")
				return nil, &failure
			}
		} else {
			matches = []string{fullPattern}
		}
		for _, matchSlash := range matches {
			if !strings.HasPrefix(matchSlash, wsPrefix) {
				failure := failureCompletion(0, "artifact_invalid", "artifact path escapes the workspace: "+pattern, "")
				return nil, &failure
			}
			name := strings.TrimPrefix(matchSlash, wsPrefix)
			osRel := filepath.FromSlash(matchSlash)
			info, err := jobRoot.Stat(osRel)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					failure := failureCompletion(0, "artifact_missing", "declared artifact is missing: "+name, "")
					return nil, &failure
				}
				failure := failureCompletion(0, "artifact_invalid", "declared artifact is invalid or escapes job directory: "+name, "")
				return nil, &failure
			}
			if info.IsDir() {
				failure := failureCompletion(0, "artifact_invalid", "declared artifact path is a directory: "+name, "")
				return nil, &failure
			}
			if !info.Mode().IsRegular() {
				failure := failureCompletion(0, "artifact_invalid", "declared artifact is not a regular file: "+name, "")
				return nil, &failure
			}
			if info.Size() > maxJobArtifactBytes {
				failure := failureCompletion(0, "artifact_too_large", "declared artifact exceeds size limit: "+name, "")
				return nil, &failure
			}
			source, err := PrepareUploadFileInRoot(jobRoot, osRel)
			if err != nil {
				failure := failureCompletion(0, "artifact_invalid", "declared artifact could not be read safely: "+name, "")
				return nil, &failure
			}
			byName[name] = collectedArtifact{Name: name, ContentType: contentTypeForPath(name), Source: source}
		}
	}
	if len(byName) > maxJobArtifacts {
		failure := failureCompletion(0, "artifact_invalid", "too many declared artifacts", "")
		return nil, &failure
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

func contentTypeForPath(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".step", ".stp":
		return "model/step"
	case ".csv":
		return "text/csv"
	case ".json":
		return "application/json"
	case ".pdf":
		return "application/pdf"
	case ".txt", ".log", ".md":
		return "text/plain; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

func uploadGenericArtifacts(ctx context.Context, client *Client, job *PickedJob, artifacts []collectedArtifact, logTail string) ([]ArtifactDescriptor, *Completion) {
	descriptors := make([]ArtifactDescriptor, 0, len(artifacts))
	for _, artifact := range artifacts {
		target, err := client.CreateArtifactUploadTarget(ctx, job.ID, job.JobToken, artifact.Source.SHA256, artifact.Source.SizeBytes)
		if err != nil {
			failure := failureCompletion(0, "artifact_upload_failed", "artifact upload target failed for "+artifact.Name, logTail)
			return nil, &failure
		}
		if !target.AlreadyPresent {
			if err := client.UploadFile(ctx, target.UploadURL, artifact.Source); err != nil {
				failure := failureCompletion(0, "artifact_upload_failed", "artifact upload failed for "+artifact.Name, logTail)
				return nil, &failure
			}
		}
		descriptors = append(descriptors, ArtifactDescriptor{
			Name: artifact.Name, ContentType: artifact.ContentType,
			SizeBytes: artifact.Source.SizeBytes, SHA256: artifact.Source.SHA256,
		})
	}
	return descriptors, nil
}

var _ io.Writer = (*boundedLogBuffer)(nil)
