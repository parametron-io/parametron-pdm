package runner

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Worker registers a runner with PDM, heartbeats, polls for jobs, and runs the
// Engine CLI executor.
type Worker struct {
	Config            Config
	Client            *Client
	Executor          *EngineExecutor
	ShellExecutor     *ShellExecutor
	ContainerExecutor *ContainerExecutor
	ContainerRuntime  ContainerRuntime
}

// NewWorker builds a Worker from config.
func NewWorker(cfg Config) *Worker {
	client := &Client{
		BaseURL:             strings.TrimRight(cfg.PDMURL, "/"),
		Token:               cfg.Token,
		HTTP:                &http.Client{},
		TransferIdleTimeout: cfg.TransferIdleTimeout,
	}
	interpreter := cfg.ShellInterpreter
	if strings.TrimSpace(interpreter) == "" {
		interpreter = DefaultShellInterpreter
	}
	containerRuntime := cfg.ContainerRuntime
	if strings.TrimSpace(containerRuntime) == "" {
		containerRuntime = DefaultContainerRuntime
	}
	return &Worker{
		Config:            cfg,
		Client:            client,
		Executor:          &EngineExecutor{EngineBin: cfg.EngineBin, Client: client},
		ShellExecutor:     &ShellExecutor{Client: client, Interpreter: interpreter},
		ContainerExecutor: &ContainerExecutor{Client: client, Runtime: CommandContainerRuntime{RuntimeBin: containerRuntime}},
	}
}

// Run registers the runner and processes jobs until the context is canceled or
// one cycle completes in once mode.
func (w *Worker) Run(ctx context.Context) error {
	capabilities := w.effectiveCapabilities()
	registration, err := w.Client.Register(ctx, RegistrationRequest{
		Name:          w.Config.Name,
		OS:            w.Config.OS,
		EngineVersion: w.Config.EngineVersion,
		Adapters:      w.Config.Adapters,
		Capabilities:  capabilities,
		LicenseSlots:  w.Config.LicenseSlots,
		Scope:         w.Config.Scope,
	})
	if err != nil {
		return fmt.Errorf("register runner: %w", err)
	}
	runnerID := registration.ID
	if strings.TrimSpace(registration.RunnerToken) != "" {
		// Adopt the per-runner credential issued by registration (legacy
		// shared-token migration path) for subsequent heartbeat/pick calls.
		w.Client.Token = registration.RunnerToken
	}
	slog.Info("parametron-runner registered", "runner_id", runnerID, "name", registration.Name)
	if err := w.Client.Heartbeat(ctx, runnerID); err != nil {
		return fmt.Errorf("heartbeat runner: %w", err)
	}

	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	var heartbeatWG sync.WaitGroup
	heartbeatWG.Add(1)
	go func() {
		defer heartbeatWG.Done()
		w.heartbeatLoop(heartbeatCtx, runnerID)
	}()
	defer func() {
		stopHeartbeat()
		heartbeatWG.Wait()
	}()

	if w.Config.Once {
		job, err := w.Client.Pick(ctx, runnerID)
		if err != nil {
			return fmt.Errorf("pick task: %w", err)
		}
		if job == nil {
			return nil
		}
		return w.processJob(ctx, job)
	}

	pollTicker := time.NewTicker(w.Config.PollInterval)
	defer pollTicker.Stop()

	w.pollOnce(ctx, runnerID)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-pollTicker.C:
			w.pollOnce(ctx, runnerID)
		}
	}
}

// heartbeatLoop sends periodic heartbeats independently of job execution so a
// long-running job never lets the runner become stale. Failed heartbeats are
// logged and never terminate the job; the loop stops when ctx is canceled.
func (w *Worker) heartbeatLoop(ctx context.Context, runnerID int64) {
	ticker := time.NewTicker(w.Config.HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.Client.Heartbeat(ctx, runnerID); err != nil {
				if ctx.Err() != nil {
					return
				}
				slog.Warn("runner heartbeat failed", "error", err)
			}
		}
	}
}

func (w *Worker) effectiveCapabilities() []string {
	capabilities := append([]string{}, w.Config.Capabilities...)
	if len(capabilities) == 0 {
		capabilities = []string{"engine", "shell"}
	}
	hasContainer := false
	for _, capability := range capabilities {
		if capability == "container" {
			hasContainer = true
			break
		}
	}
	// Injecting a container runtime (worker.ContainerRuntime) or replacing the
	// executor runtime with a non-default adapter makes container execution
	// explicitly available for that worker instance.
	containerInjected := w.ContainerRuntime != nil
	if !containerInjected && w.ContainerExecutor != nil && w.ContainerExecutor.Runtime != nil {
		if _, defaultRuntime := w.ContainerExecutor.Runtime.(CommandContainerRuntime); !defaultRuntime {
			containerInjected = true
		}
	}
	if containerInjected && !hasContainer {
		capabilities = append(capabilities, "container")
	}
	return capabilities
}

func (w *Worker) pollOnce(ctx context.Context, runnerID int64) {
	job, err := w.Client.Pick(ctx, runnerID)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("runner pick failed", "error", err)
		}
		return
	}
	if job == nil {
		return
	}
	if err := w.processJob(ctx, job); err != nil {
		if ctx.Err() == nil {
			slog.Warn("runner job processing failed", "error", err, "job_id", job.ID)
		}
	}
}

func (w *Worker) processJob(ctx context.Context, job *PickedJob) error {
	completion := w.executeJob(ctx, job)

	var completeCtx context.Context
	var cancel context.CancelFunc
	if ctx.Err() != nil {
		completeCtx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	} else {
		completeCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
	}
	defer cancel()
	if err := w.Client.Complete(completeCtx, job.ID, job.JobToken, completion); err != nil {
		return fmt.Errorf("complete job %d: %w", job.ID, err)
	}
	slog.Info("runner job completed", "job_id", job.ID, "status", completion.Status, "executor", job.Executor)
	return nil
}

func (w *Worker) executeJob(ctx context.Context, job *PickedJob) Completion {
	executor := strings.TrimSpace(job.Executor)
	if executor == "" {
		executor = strings.TrimSpace(job.JobDefinition.Executor)
	}
	if executor == "" {
		executor = "engine"
	}
	switch executor {
	case "engine":
		engine := w.Executor
		if engine == nil {
			engine = &EngineExecutor{EngineBin: w.Config.EngineBin, Client: w.Client}
		}
		return engine.RunJob(ctx, job, w.Config.WorkDir, w.Config.JobTimeout)
	case "shell":
		shell := w.ShellExecutor
		if shell == nil {
			interpreter := w.Config.ShellInterpreter
			if strings.TrimSpace(interpreter) == "" {
				interpreter = DefaultShellInterpreter
			}
			shell = &ShellExecutor{Client: w.Client, Interpreter: interpreter}
		}
		return shell.RunJob(ctx, job, w.Config.WorkDir, w.Config.JobTimeout)
	case "container":
		container := w.ContainerExecutor
		if w.ContainerRuntime != nil {
			container = &ContainerExecutor{Client: w.Client, Runtime: w.ContainerRuntime}
		}
		if container == nil {
			runtime := w.Config.ContainerRuntime
			if strings.TrimSpace(runtime) == "" {
				runtime = DefaultContainerRuntime
			}
			container = &ContainerExecutor{Client: w.Client, Runtime: CommandContainerRuntime{RuntimeBin: runtime}}
		}
		return container.RunJob(ctx, job, w.Config.WorkDir, w.Config.JobTimeout)
	default:
		return failureCompletion(1, "unsupported_executor", "unsupported job executor: "+executor, "")
	}
}
