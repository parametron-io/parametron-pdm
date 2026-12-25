package runner

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// Worker registers a runner with PDM, heartbeats, polls for jobs, and runs the
// Engine CLI executor.
type Worker struct {
	Config   Config
	Client   *Client
	Executor *EngineExecutor
}

// NewWorker builds a Worker from config.
func NewWorker(cfg Config) *Worker {
	client := &Client{
		BaseURL: strings.TrimRight(cfg.PDMURL, "/"),
		Token:   cfg.Token,
		HTTP:    &http.Client{},
	}
	return &Worker{
		Config:   cfg,
		Client:   client,
		Executor: &EngineExecutor{EngineBin: cfg.EngineBin, Client: client},
	}
}

// Run registers the runner and processes jobs until the context is canceled or
// one cycle completes in once mode.
func (w *Worker) Run(ctx context.Context) error {
	registration, err := w.Client.Register(ctx, RegistrationRequest{
		Name:          w.Config.Name,
		OS:            w.Config.OS,
		EngineVersion: w.Config.EngineVersion,
		Adapters:      w.Config.Adapters,
		LicenseSlots:  w.Config.LicenseSlots,
		Scope:         w.Config.Scope,
	})
	if err != nil {
		return fmt.Errorf("register runner: %w", err)
	}
	runnerID := registration.ID
	slog.Info("parametron-runner registered", "runner_id", runnerID, "name", registration.Name)
	if err := w.Client.Heartbeat(ctx, runnerID); err != nil {
		return fmt.Errorf("heartbeat runner: %w", err)
	}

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

	heartbeatTicker := time.NewTicker(w.Config.HeartbeatInterval)
	defer heartbeatTicker.Stop()
	pollTicker := time.NewTicker(w.Config.PollInterval)
	defer pollTicker.Stop()

	w.pollOnce(ctx, runnerID)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-heartbeatTicker.C:
			if err := w.Client.Heartbeat(ctx, runnerID); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				slog.Warn("runner heartbeat failed", "error", err)
			}
		case <-pollTicker.C:
			w.pollOnce(ctx, runnerID)
		}
	}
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
	completion := w.Executor.RunJob(ctx, job, w.Config.WorkDir, w.Config.JobTimeout)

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
	slog.Info("runner job completed", "job_id", job.ID, "status", completion.Status)
	return nil
}
