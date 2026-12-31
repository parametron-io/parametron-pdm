//go:build linux

package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"parametron/internal/pdm/model"
)

func waitGoneForTest(t *testing.T, pid int, deadline time.Duration) {
	t.Helper()
	until := time.Now().Add(deadline)
	for {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("process %d still alive", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCleanupJobProcessesKillsAndReapsTreeDescendants(t *testing.T) {
	user := &jobUser{Username: "self", UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	setsidPath, err := exec.LookPath("setsid")
	if err != nil {
		setsidPath = "/usr/bin/setsid"
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		sleepPath = "/bin/sleep"
	}
	envPath, err := exec.LookPath("env")
	if err != nil {
		envPath = "/usr/bin/env"
	}
	cases := map[string]*exec.Cmd{
		"setsid":      exec.Command(setsidPath, sleepPath, "60"),
		"env-cleared": exec.Command(envPath, "-i", sleepPath, "60"),
	}
	for name, command := range cases {
		t.Run(name, func(t *testing.T) {
			if err := command.Start(); err != nil {
				t.Fatalf("start child process: %v", err)
			}
			pid := command.Process.Pid
			_ = command.Process.Release()
			if err := syscall.Kill(pid, 0); err != nil {
				t.Fatalf("child process %d not running after start: %v", pid, err)
			}
			if err := cleanupJobProcesses(user); err != nil {
				t.Fatalf("cleanupJobProcesses: %v", err)
			}
			waitGoneForTest(t, pid, 2*time.Second)
		})
	}
}

func TestExecutorFailsJobWhenProcessCleanupFails(t *testing.T) {
	original := jobProcessCleanupFunc
	t.Cleanup(func() { jobProcessCleanupFunc = original })
	jobProcessCleanupFunc = func(*jobUser) error { return errors.New("leftover process") }
	executor := &ShellExecutor{Client: &Client{Token: "jt"}}
	completion := executor.RunJob(context.Background(), &PickedJob{
		ID: 694, Executor: "shell", JobToken: "jt",
		JobDefinition: model.JobDefinition{Executor: "shell", Script: "exit 0"},
	}, t.TempDir(), 5*time.Second)
	if completion.Status != "failed" || completion.Failure == nil || completion.Failure.Code != "job_process_cleanup_failed" {
		t.Fatalf("cleanup failure completion = %+v, want failed/job_process_cleanup_failed", completion)
	}
}
