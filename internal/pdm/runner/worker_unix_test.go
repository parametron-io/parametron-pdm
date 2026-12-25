//go:build unix

package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/runner"
)

func TestWorkerCancellationReportsCanceledAndKillsProcessGroup(t *testing.T) {
	env := newPDMEnv(t)
	t.Setenv("FAKE_ENGINE_MODE", "slow")
	pidFile := filepath.Join(t.TempDir(), "engine.pid")
	t.Setenv("FAKE_ENGINE_PID_FILE", pidFile)
	job := createJob(t, env)
	cfg := workerConfig(env, writeFakeEngine(t), filepath.Join(t.TempDir(), "work"))
	cfg.JobTimeout = 10 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runner.NewWorker(cfg).Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, err := os.ReadFile(pidFile); err == nil && len(strings.TrimSpace(string(data))) > 0 {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("fake engine did not start in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop after cancellation")
	}

	result, err := env.service.GetJob(context.Background(), env.user, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if result.Status != model.JobCanceled || result.Failure == nil || result.Failure.Code != "job_canceled" {
		t.Fatalf("unexpected canceled job: %+v", result)
	}

	pidData, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil {
		t.Fatalf("parse pid: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("engine process %d still alive after cancellation", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
