package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

// ShellExecutor runs repository-declared shell jobs in a confined workspace
// with a controlled environment, process-group timeout/cancellation, bounded
// log capture, and declared artifact upload.
type ShellExecutor struct {
	Client      *Client
	Interpreter string
	JobUser     *jobUser
}

func (e *ShellExecutor) RunJob(ctx context.Context, job *PickedJob, workDir string, timeout time.Duration) Completion {
	client := e.Client
	if client == nil {
		client = &Client{}
	}
	if job == nil {
		return failureCompletion(1, "invalid_job", "job is required", "")
	}
	definition := job.JobDefinition
	ws, failure := prepareGenericWorkspaceForUser(ctx, client, job, workDir, e.JobUser)
	if failure != nil {
		return *failure
	}
	defer ws.cleanup()
	jobRoot, err := os.OpenRoot(ws.JobDir)
	if err != nil {
		return failureCompletion(1, "workspace_prepare_failed", "failed to open job directory root", "")
	}
	defer jobRoot.Close()
	workingDir, _, err := resolveWorkingDirectory(ws.Workspace, definition.WorkingDirectory)
	if err != nil {
		if errors.Is(err, errWorkingDirectoryMissing) {
			return failureCompletion(1, "working_directory_missing", "shell working_directory does not exist", "")
		}
		return failureCompletion(1, "invalid_working_directory", "shell working_directory is not confined to the workspace", "")
	}
	var command *exec.Cmd
	script := strings.TrimSpace(definition.Script)
	switch {
	case script != "":
		interpreter := strings.TrimSpace(e.Interpreter)
		if interpreter == "" {
			interpreter = defaultShellExec
		}
		command = exec.Command(interpreter, "-c", definition.Script)
	case len(definition.Command) > 0:
		command = exec.Command(definition.Command[0], definition.Command[1:]...)
	default:
		return failureCompletion(1, "invalid_job_definition", "shell job requires command or script", "")
	}
	command.Dir = workingDir
	marker := ""
	if e.JobUser != nil {
		marker, err = newJobMarker()
		if err != nil {
			return failureCompletion(1, "workspace_prepare_failed", "failed to initialize job process tracking", "")
		}
	}
	command.Env = appendJobMarker(buildShellEnvironment(ws, definition.Environment), marker)
	if e.JobUser != nil {
		command.WaitDelay = jobProcessWaitDelay
	}
	exitCode, outcome, logTail, startErr := executeBoundedCommandWithMarker(ctx, command, effectiveJobTimeout(timeout, definition), e.JobUser, marker)
	if startErr != nil {
		return failureCompletion(-1, "shell_start_failed", "failed to start shell process", "")
	}
	if failure := classifyGenericProcessOutcome("shell", exitCode, outcome, logTail); failure != nil {
		return *failure
	}
	artifacts, failure := collectJobArtifactsInRoot(jobRoot, "workspace", definition.Artifacts)
	if failure != nil {
		failure.Failure.LogTail = logTail
		return *failure
	}
	descriptors, failure := uploadGenericArtifacts(ctx, client, job, artifacts, logTail)
	if failure != nil {
		return *failure
	}
	return Completion{Status: "passed", ExitCode: 0, Artifacts: descriptors}
}
