package runner_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/runner"
	"parametron/internal/pdm/service"
)

func updateRunnerConfigFile(t *testing.T, env *pdmEnv, path string, content []byte, key string) {
	t.Helper()
	ctx := context.Background()
	project, err := env.service.GetProject(ctx, env.user, "project-a")
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	configRepoID := project.ConfigRepoID
	branchName := "cfg-" + key
	if _, err := env.service.CreateBranch(ctx, env.user, configRepoID, service.CreateBranchInput{Name: branchName, StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("config branch: %v", err)
	}
	checkout, err := env.service.Checkout(ctx, env.user, configRepoID, service.CheckoutInput{Branch: branchName, Paths: []string{path}}, apiMeta())
	if err != nil {
		t.Fatalf("config checkout: %v", err)
	}
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	if _, err := env.objects.Put(ctx, digest, bytes.NewReader(content)); err != nil {
		t.Fatalf("upload config: %v", err)
	}
	if _, err := env.service.Checkin(ctx, env.user, configRepoID, service.CheckinInput{
		Branch: branchName, BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: key,
		Changes: []model.CheckinChange{{Path: path, Action: string(model.ActionModify), SHA256: digest}},
	}, apiMeta()); err != nil {
		t.Fatalf("config checkin: %v", err)
	}
	if _, err := env.service.ReleaseLockGroup(ctx, env.user, configRepoID, checkout.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("config release lock: %v", err)
	}
	pr, err := env.service.CreatePullRequest(ctx, env.user, configRepoID, service.CreatePullRequestInput{
		Title: "Config update " + key, Body: "config change", SourceBranch: branchName, TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("config PR: %v", err)
	}
	if _, err := env.service.AddPullRequestReview(ctx, env.user, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("config review: %v", err)
	}
	if _, err := env.service.ReleasePullRequest(ctx, env.user, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("config release pr: %v", err)
	}
}

func configureGenericTemplate(t *testing.T, env *pdmEnv, jobYAML, key string) {
	t.Helper()
	content := []byte("apiVersion: parametron.pdm/v1\nkind: JobTemplate\njobs:\n" + jobYAML)
	updateRunnerConfigFile(t, env, "templates/ci.yaml", content, key)
}

func createGenericJob(t *testing.T, env *pdmEnv, definition string) model.Job {
	t.Helper()
	job, err := env.service.CreateJob(context.Background(), env.user, env.repoID, service.CreateJobInput{
		CommitSHA: env.commitSHA, JobDefinition: definition,
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateJob(%s): %v", definition, err)
	}
	return job
}

func TestShellWorkerSuccessArtifactsEnvironmentAndConfinement(t *testing.T) {
	env := newPDMEnv(t)
	t.Setenv("PDM_BOOTSTRAP_TOKEN", "bootstrap-secret-value")
	t.Setenv("PARAMETRON_RUNNER_TOKEN", "runner-secret-value")
	configureGenericTemplate(t, env, `  - name: shell-lint
    workflow: shell
    working_directory: src
    script: |
      set -eu
      mkdir -p ../out
      cat input.txt > ../out/result.txt
      printf '%s|%s|%s|%s|%s' "$PATH" "$HOME" "$TMPDIR" "$MESSAGE" "${PDM_BOOTSTRAP_TOKEN:-unset}" > ../out/env.txt
    environment:
      MESSAGE: hello
    artifacts:
      - out/result.txt
      - out/env.txt
    required_capabilities: [shell-lint]
    timeout_seconds: 30
`, "generic-shell-success")
	job := createGenericJob(t, env, "shell-lint")
	workDir := filepath.Join(t.TempDir(), "work")
	cfg := workerConfig(env, writeFakeEngine(t), workDir)
	cfg.Capabilities = []string{"shell", "shell-lint"}
	if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
		t.Fatalf("worker run: %v", err)
	}
	result, err := env.service.GetJob(context.Background(), env.user, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if result.Status != model.JobPassed || result.Executor != "shell" || result.ExitCode == nil || *result.ExitCode != 0 ||
		len(result.Artifacts) != 2 || result.Artifacts[0].Name != "out/env.txt" || result.Artifacts[1].Name != "out/result.txt" {
		t.Fatalf("unexpected shell job result: %+v artifacts=%+v", result, result.Artifacts)
	}
	envData, err := env.objects.Read(context.Background(), result.Artifacts[0].SHA256)
	if err != nil {
		t.Fatalf("read env artifact: %v", err)
	}
	envText := string(envData)
	if !strings.Contains(envText, "|hello|unset") || strings.Contains(envText, "bootstrap-secret-value") ||
		strings.Contains(envText, "runner-secret-value") || !strings.Contains(envText, workDir) {
		t.Fatalf("controlled environment artifact = %q", envText)
	}
	resultData, err := env.objects.Read(context.Background(), result.Artifacts[1].SHA256)
	if err != nil || string(resultData) != "input-content\n" {
		t.Fatalf("result artifact = %q err=%v", resultData, err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "jobs", fmt.Sprintf("%d", job.ID))); !os.IsNotExist(err) {
		t.Fatalf("shell job workspace was not cleaned up")
	}
	var auditMeta string
	if err := env.db.QueryRowContext(context.Background(), `SELECT metadata_json FROM audit_events WHERE action = 'job.completed' AND id = (SELECT MAX(id) FROM audit_events WHERE action = 'job.completed')`).Scan(&auditMeta); err != nil || !strings.Contains(auditMeta, `"executor":"shell"`) {
		t.Fatalf("job.completed audit = %q err=%v", auditMeta, err)
	}
}

func TestShellWorkerFailureAndTimeoutClassification(t *testing.T) {
	t.Run("nonzero exit", func(t *testing.T) {
		env := newPDMEnv(t)
		configureGenericTemplate(t, env, `  - name: shell-fail
    workflow: shell
    script: |
      echo "shell failed" >&2
      exit 9
`, "generic-shell-fail")
		job := createGenericJob(t, env, "shell-fail")
		cfg := workerConfig(env, writeFakeEngine(t), filepath.Join(t.TempDir(), "work"))
		cfg.Capabilities = []string{"shell"}
		if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
			t.Fatalf("worker run: %v", err)
		}
		result, err := env.service.GetJob(context.Background(), env.user, job.ID)
		if err != nil || result.Status != model.JobFailed || result.ExitCode == nil || *result.ExitCode != 9 ||
			result.Failure == nil || result.Failure.Code != "shell_exit_nonzero" ||
			!strings.Contains(result.Failure.Message, "9") || !strings.Contains(result.Failure.LogTail, "shell failed") ||
			len(result.Artifacts) != 0 {
			t.Fatalf("unexpected failed shell job: %+v err=%v", result, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		env := newPDMEnv(t)
		configureGenericTemplate(t, env, `  - name: shell-slow
    workflow: shell
    script: |
      echo starting
      sleep 5
`, "generic-shell-timeout")
		job := createGenericJob(t, env, "shell-slow")
		cfg := workerConfig(env, writeFakeEngine(t), filepath.Join(t.TempDir(), "work"))
		cfg.Capabilities = []string{"shell"}
		cfg.JobTimeout = 200 * time.Millisecond
		started := time.Now()
		if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
			t.Fatalf("worker run: %v", err)
		}
		if elapsed := time.Since(started); elapsed > 3*time.Second {
			t.Fatalf("shell timeout took too long: %v", elapsed)
		}
		result, err := env.service.GetJob(context.Background(), env.user, job.ID)
		if err != nil || result.Status != model.JobFailed || result.Failure == nil ||
			result.Failure.Code != "job_timeout" || !strings.Contains(result.Failure.LogTail, "starting") {
			t.Fatalf("unexpected timeout shell job: %+v err=%v", result, err)
		}
	})
}

type fakeContainerRuntime struct {
	mu       sync.Mutex
	requests []runner.ContainerExecutionRequest
	handler  func(ctx context.Context, request runner.ContainerExecutionRequest, stdout io.Writer) (int, error)
}

func (f *fakeContainerRuntime) Run(ctx context.Context, request runner.ContainerExecutionRequest, stdout, stderr io.Writer) (int, error) {
	f.mu.Lock()
	copied := request
	copied.Command = append([]string(nil), request.Command...)
	copied.Environment = map[string]string{}
	for k, v := range request.Environment {
		copied.Environment[k] = v
	}
	f.requests = append(f.requests, copied)
	handler := f.handler
	f.mu.Unlock()
	if handler == nil {
		return 0, nil
	}
	return handler(ctx, request, stdout)
}

func TestContainerExecutorFakeRuntimeArtifactsLogsAndEnvironmentBoundary(t *testing.T) {
	env := newPDMEnv(t)
	t.Setenv("PDM_BOOTSTRAP_TOKEN", "container-bootstrap-secret")
	configureGenericTemplate(t, env, `  - name: container-build
    workflow: container
    image: ghcr.io/example/build:1.0
    working_directory: src
    command: ["/bin/echo", "build"]
    environment:
      MESSAGE: container-hello
    artifacts:
      - out/container.txt
    required_capabilities: [container-build]
`, "generic-container-success")
	job := createGenericJob(t, env, "container-build")
	fake := &fakeContainerRuntime{handler: func(ctx context.Context, request runner.ContainerExecutionRequest, stdout io.Writer) (int, error) {
		if err := os.MkdirAll(filepath.Join(request.WorkspaceDir, "out"), 0o755); err != nil {
			return 1, err
		}
		if err := os.WriteFile(filepath.Join(request.WorkspaceDir, "out", "container.txt"), []byte("container output\n"), 0o644); err != nil {
			return 1, err
		}
		_, _ = io.WriteString(stdout, "container log line\n")
		return 0, nil
	}}
	cfg := workerConfig(env, writeFakeEngine(t), filepath.Join(t.TempDir(), "work"))
	cfg.Capabilities = []string{"container", "container-build"}
	worker := runner.NewWorker(cfg)
	worker.ContainerRuntime = fake
	if err := worker.Run(context.Background()); err != nil {
		t.Fatalf("worker run: %v", err)
	}
	result, err := env.service.GetJob(context.Background(), env.user, job.ID)
	if err != nil || result.Status != model.JobPassed || result.Executor != "container" || len(result.Artifacts) != 1 ||
		result.Artifacts[0].Name != "out/container.txt" {
		t.Fatalf("unexpected container job result: %+v err=%v", result, err)
	}
	data, err := env.objects.Read(context.Background(), result.Artifacts[0].SHA256)
	if err != nil || string(data) != "container output\n" {
		t.Fatalf("container artifact = %q err=%v", data, err)
	}
	fake.mu.Lock()
	requests := append([]runner.ContainerExecutionRequest(nil), fake.requests...)
	fake.mu.Unlock()
	if len(requests) != 1 || requests[0].Image != "ghcr.io/example/build:1.0" ||
		requests[0].WorkingDirectory != "src" || len(requests[0].Command) != 2 ||
		requests[0].Environment["MESSAGE"] != "container-hello" {
		t.Fatalf("container runtime request = %+v", requests)
	}
	for key := range requests[0].Environment {
		if strings.HasPrefix(strings.ToUpper(key), "PDM_") || strings.HasPrefix(strings.ToUpper(key), "PARAMETRON_") {
			t.Fatalf("container environment leaked reserved key %q", key)
		}
	}
	var auditMeta string
	if err := env.db.QueryRowContext(context.Background(), `SELECT metadata_json FROM audit_events WHERE action = 'job.completed' AND id = (SELECT MAX(id) FROM audit_events WHERE action = 'job.completed')`).Scan(&auditMeta); err != nil || !strings.Contains(auditMeta, `"executor":"container"`) {
		t.Fatalf("job.completed audit = %q err=%v", auditMeta, err)
	}
}

func TestContainerExecutorFailureTimeoutAndCancelClassification(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "work")
	definition := model.JobDefinition{Executor: "container", Image: "example/image:1", Command: []string{"echo", "x"}}
	job := &runner.PickedJob{ID: 77, Executor: "container", JobDefinition: definition}
	failureRuntime := &fakeContainerRuntime{handler: func(ctx context.Context, request runner.ContainerExecutionRequest, stdout io.Writer) (int, error) {
		_, _ = io.WriteString(stdout, "container failed\n")
		return 7, nil
	}}
	executor := &runner.ContainerExecutor{Runtime: failureRuntime}
	completion := executor.RunJob(context.Background(), job, workDir, time.Second)
	if completion.Status != "failed" || completion.ExitCode != 7 || completion.Failure == nil ||
		completion.Failure.Code != "container_exit_nonzero" || !strings.Contains(completion.Failure.LogTail, "container failed") {
		t.Fatalf("container failure completion = %+v", completion)
	}

	blockingRuntime := &fakeContainerRuntime{handler: func(ctx context.Context, request runner.ContainerExecutionRequest, stdout io.Writer) (int, error) {
		<-ctx.Done()
		return -1, ctx.Err()
	}}
	executor.Runtime = blockingRuntime
	completion = executor.RunJob(context.Background(), job, workDir, 150*time.Millisecond)
	if completion.Status != "failed" || completion.Failure == nil || completion.Failure.Code != "job_timeout" {
		t.Fatalf("container timeout completion = %+v", completion)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan runner.Completion, 1)
	go func() { done <- executor.RunJob(ctx, job, workDir, 5*time.Second) }()
	time.Sleep(80 * time.Millisecond)
	cancel()
	select {
	case completion = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("container cancel did not return")
	}
	if completion.Status != "canceled" || completion.Failure == nil || completion.Failure.Code != "job_canceled" {
		t.Fatalf("container cancel completion = %+v", completion)
	}
	// Missing working directory and invalid runtime error classification.
	badJob := &runner.PickedJob{ID: 78, Executor: "container", JobDefinition: model.JobDefinition{
		Executor: "container", Image: "example/image:1", Command: []string{"echo"}, WorkingDirectory: "missing-dir",
	}}
	executor.Runtime = failureRuntime
	completion = executor.RunJob(context.Background(), badJob, workDir, time.Second)
	if completion.Status != "failed" || completion.Failure == nil || completion.Failure.Code != "working_directory_missing" {
		t.Fatalf("container missing working dir completion = %+v", completion)
	}
}

func TestRunnerConfigCapabilitiesAndExecutorFlags(t *testing.T) {
	cfg, err := runner.Parse([]string{"--token", "t", "--capabilities", "engine, shell, container", "--shell-interpreter", "/bin/sh", "--container-runtime", "podman"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(cfg.Capabilities) != 3 || cfg.Capabilities[0] != "engine" || cfg.Capabilities[1] != "shell" || cfg.Capabilities[2] != "container" ||
		cfg.ShellInterpreter != "/bin/sh" || cfg.ContainerRuntime != "podman" {
		t.Fatalf("generic config = %+v", cfg)
	}
	defaults, err := runner.Parse([]string{"--token", "t"}, &bytes.Buffer{})
	if err != nil || len(defaults.Capabilities) != 2 || defaults.Capabilities[0] != "engine" || defaults.Capabilities[1] != "shell" ||
		defaults.ShellInterpreter != runner.DefaultShellInterpreter || defaults.ContainerRuntime != runner.DefaultContainerRuntime {
		t.Fatalf("default generic config = %+v err=%v", defaults, err)
	}
	for _, args := range [][]string{
		{"--token", "t", "--capabilities", " "},
		{"--token", "t", "--capabilities", "engine,engine"},
		{"--token", "t", "--capabilities", "Bad Cap"},
		{"--token", "t", "--shell-interpreter", " "},
		{"--token", "t", "--container-runtime", " "},
	} {
		if _, err := runner.Parse(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("expected config error for %v", args)
		}
	}
}
