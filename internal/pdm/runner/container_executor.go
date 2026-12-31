package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ContainerExecutionRequest is the injectable runtime execution request.
type ContainerExecutionRequest struct {
	JobID            int64
	Image            string
	Command          []string
	WorkingDirectory string
	Environment      map[string]string
	WorkspaceDir     string
}

// ContainerRuntime executes one container job. Implementations must honor ctx
// cancellation and write bounded/streaming output to stdout/stderr.
type ContainerRuntime interface {
	Run(ctx context.Context, request ContainerExecutionRequest, stdout, stderr io.Writer) (int, error)
}

// CommandContainerRuntime runs a container through an external runtime binary
// (default docker) with no network, a read-write workspace bind mount, and
// only declared environment variables (never host environment/secrets).
type CommandContainerRuntime struct {
	RuntimeBin string
}

func (r CommandContainerRuntime) Run(ctx context.Context, request ContainerExecutionRequest, stdout, stderr io.Writer) (int, error) {
	bin := strings.TrimSpace(r.RuntimeBin)
	if bin == "" {
		bin = defaultContainerExec
	}
	containerWorkDir := "/workspace"
	if wd := strings.TrimSpace(request.WorkingDirectory); wd != "" && wd != "." {
		containerWorkDir = "/workspace/" + strings.ReplaceAll(wd, "\\", "/")
	}
	args := []string{
		"run", "--rm", "--network=none",
		"-v", request.WorkspaceDir + ":/workspace:rw",
		"-w", containerWorkDir,
	}
	keys := make([]string, 0, len(request.Environment))
	for key := range request.Environment {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, "-e", key+"="+request.Environment[key])
	}
	args = append(args, request.Image)
	args = append(args, request.Command...)
	command := exec.Command(bin, args...)
	command.Stdout = stdout
	command.Stderr = stderr
	prepareProcessGroup(command)
	if err := command.Start(); err != nil {
		return -1, errors.New("container runtime start failed")
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- command.Wait() }()
	select {
	case waitErr := <-waitCh:
		if waitErr == nil {
			return 0, nil
		}
		return exitCodeFromWait(waitErr), nil
	case <-ctx.Done():
		killProcessGroup(command)
		waitErr := <-waitCh
		exitCode := exitCodeFromWait(waitErr)
		if waitErr == nil {
			exitCode = 0
		}
		return exitCode, ctx.Err()
	}
}

// ContainerExecutor materializes the workspace, invokes the injected or
// command container runtime, collects declared artifacts, and reports completion.
type ContainerExecutor struct {
	Client  *Client
	Runtime ContainerRuntime
}

func (e *ContainerExecutor) RunJob(ctx context.Context, job *PickedJob, workDir string, timeout time.Duration) Completion {
	client := e.Client
	if client == nil {
		client = &Client{}
	}
	if job == nil {
		return failureCompletion(1, "invalid_job", "job is required", "")
	}
	definition := job.JobDefinition
	ws, failure := prepareGenericWorkspace(ctx, client, job, workDir)
	if failure != nil {
		return *failure
	}
	defer ws.cleanup()
	jobRoot, err := os.OpenRoot(ws.JobDir)
	if err != nil {
		return failureCompletion(1, "workspace_prepare_failed", "failed to open job directory root", "")
	}
	defer jobRoot.Close()
	_, relWorkDir, err := resolveWorkingDirectory(ws.Workspace, definition.WorkingDirectory)
	if err != nil {
		if errors.Is(err, errWorkingDirectoryMissing) {
			return failureCompletion(1, "working_directory_missing", "container working_directory does not exist", "")
		}
		return failureCompletion(1, "invalid_working_directory", "container working_directory is not confined to the workspace", "")
	}
	image := strings.TrimSpace(definition.Image)
	if image == "" {
		return failureCompletion(1, "invalid_job_definition", "container job requires image", "")
	}
	var command []string
	if strings.TrimSpace(definition.Script) != "" {
		command = []string{"/bin/sh", "-c", definition.Script}
	} else if len(definition.Command) > 0 {
		command = append([]string{}, definition.Command...)
	} else {
		return failureCompletion(1, "invalid_job_definition", "container job requires command or script", "")
	}
	environment := map[string]string{}
	for key, value := range definition.Environment {
		if isReservedEnvironmentKey(key) {
			continue
		}
		environment[key] = value
	}
	runtime := e.Runtime
	if runtime == nil {
		runtime = CommandContainerRuntime{RuntimeBin: defaultContainerExec}
	}
	runCtx, cancel := context.WithTimeout(ctx, effectiveJobTimeout(timeout, definition))
	defer cancel()
	logCapture := newBoundedLogBuffer(maxCapturedLogBytes)
	exitCode, runErr := runtime.Run(runCtx, ContainerExecutionRequest{
		JobID: job.ID, Image: image, Command: command, WorkingDirectory: relWorkDir,
		Environment: environment, WorkspaceDir: ws.Workspace,
	}, logCapture, logCapture)
	logTail := logCapture.tail()
	if errors.Is(ctx.Err(), context.Canceled) {
		return Completion{
			Status: "canceled", ExitCode: exitCode,
			Failure: &Failure{Code: "job_canceled", Message: "job canceled", LogTail: logTail},
		}
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return failureCompletion(exitCode, "job_timeout", "job exceeded timeout", logTail)
	}
	if runErr != nil {
		return failureCompletion(exitCode, "container_runtime_failed", "container runtime failed", logTail)
	}
	if exitCode != 0 {
		return failureCompletion(exitCode, "container_exit_nonzero", "container exited with code "+strconv.Itoa(exitCode), logTail)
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
