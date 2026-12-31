//go:build unix

package runner_test

import (
	"context"
	"fmt"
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

func TestWorkerShutdownEndsJobRemovesFolderAndReportsNoResult(t *testing.T) {
	env := newPDMEnv(t)
	pidFile := filepath.Join(t.TempDir(), "shell.pid")
	configureGenericTemplate(t, env, fmt.Sprintf(`  - name: shell-shutdown
    workflow: shell
    script: |
      printf '%%s' "$$" > %q
      sleep 10
    required_capabilities: [shell]
    timeout_seconds: 30
`, pidFile), "shell-shutdown")
	job := createGenericJob(t, env, "shell-shutdown")
	workDir := filepath.Join(t.TempDir(), "work")
	jobDir := filepath.Join(workDir, "jobs", strconv.FormatInt(job.ID, 10))
	cfg := workerConfig(env, writeFakeEngine(t), workDir)
	cfg.Capabilities = []string{"shell"}
	cfg.JobTimeout = 10 * time.Second
	cfg.SuppressResultOnShutdown = true

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runner.NewWorker(cfg).Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	var pid int
	for {
		data, err := os.ReadFile(pidFile)
		if err == nil && strings.TrimSpace(string(data)) != "" {
			pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
			if err != nil {
				cancel()
				t.Fatalf("parse pid: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("shell job did not start in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(jobDir); err != nil {
		cancel()
		t.Fatalf("job folder was not created before shutdown: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker shutdown run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not stop after cancellation")
	}

	result, err := env.service.GetJob(context.Background(), env.user, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if result.Status != model.JobRunning {
		t.Fatalf("job status after shutdown = %q, want running (no result reported)", result.Status)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job process %d still alive after shutdown", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(jobDir); !os.IsNotExist(err) {
		t.Fatalf("job folder still exists after shutdown: %v", err)
	}
}
