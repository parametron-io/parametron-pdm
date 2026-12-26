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

func TestShellExecutorCancellationKillsProcessGroup(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "work")
	job := &runner.PickedJob{
		ID: 55, Executor: "shell",
		JobDefinition: model.JobDefinition{Executor: "shell", Script: "echo $$ > pid.txt\nsleep 5\n"},
	}
	executor := &runner.ShellExecutor{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan runner.Completion, 1)
	go func() { done <- executor.RunJob(ctx, job, workDir, 10*time.Second) }()
	pidPath := filepath.Join(workDir, "jobs", "55", "workspace", "pid.txt")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, err := os.ReadFile(pidPath); err == nil && strings.TrimSpace(string(data)) != "" {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("shell script did not start in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
	pidData, _ := os.ReadFile(pidPath)
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil {
		cancel()
		t.Fatalf("parse shell pid: %v", err)
	}
	cancel()
	select {
	case completion := <-done:
		if completion.Status != "canceled" || completion.Failure == nil || completion.Failure.Code != "job_canceled" {
			t.Fatalf("unexpected canceled shell completion: %+v", completion)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shell executor did not stop after cancellation")
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("shell process %d still alive after cancellation", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
