//go:build unix

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"parametron/internal/pdm/model"
)

func rootJobTempDir(t *testing.T, mode os.FileMode) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "parametron-root-job-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatalf("chmod %s: %v", dir, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func rootTestJobUser(t *testing.T) *jobUser {
	t.Helper()
	name := strings.TrimSpace(os.Getenv("PARAMETRON_TEST_JOB_USER"))
	if name == "" {
		name = "nobody"
	}
	user, err := resolveJobUser(name)
	if err != nil {
		t.Fatalf("resolveJobUser(%s): %v", name, err)
	}
	return user
}

func readJobPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil {
			if pid, parseErr := strconv.Atoi(strings.TrimSpace(string(data))); parseErr == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid file %s was not written (err=%v)", path, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitRootJobProcessGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if err == syscall.ESRCH {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("job process %d still exists: kill(0)=%v", pid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func startSameUserDecoyProcess(t *testing.T, user *jobUser) *exec.Cmd {
	t.Helper()
	path, err := exec.LookPath("sleep")
	if err != nil {
		path = "/bin/sleep"
	}
	command := exec.Command(path, "60")
	command.Env = []string{"PATH=/usr/bin:/bin"}
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: user.UID, Gid: user.GID, Groups: []uint32{},
	}}
	if err := command.Start(); err != nil {
		t.Fatalf("start same-user decoy process: %v", err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	if err := syscall.Kill(command.Process.Pid, 0); err != nil {
		t.Fatalf("same-user decoy was not running after start: %v", err)
	}
	return command
}

func rootJobUploadServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/objects") {
			var req struct {
				SHA256    string `json:"sha256"`
				SizeBytes int64  `json:"size_bytes"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(UploadTarget{
				SHA256: req.SHA256, SizeBytes: req.SizeBytes, UploadURL: "/upload/" + req.SHA256,
			})
			return
		}
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/upload/") {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestJobUserCleanupKillsSetsidDescendantsAndKeepsOtherSameUserProcesses(t *testing.T) {
	if !isRoot() {
		t.Skip("requires root to drop job privileges to --job-user")
	}
	user := rootTestJobUser(t)
	workDir := rootJobTempDir(t, 0o755)
	pidDir := rootJobTempDir(t, 0o777)
	decoy := startSameUserDecoyProcess(t, user)

	for index, tc := range []struct {
		name       string
		suffix     string
		cancel     bool
		timeout    time.Duration
		wantStatus string
		wantCode   string
	}{
		{name: "passed", suffix: "exit 0", wantStatus: "passed"},
		{name: "failed", suffix: "exit 7", wantStatus: "failed", wantCode: "shell_exit_nonzero"},
		{name: "canceled", suffix: "sleep 5", cancel: true, wantStatus: "canceled", wantCode: "job_canceled"},
		{name: "timed out", suffix: "sleep 5", timeout: 500 * time.Millisecond, wantStatus: "failed", wantCode: "job_timeout"},
	} {
		t.Run("shell "+tc.name, func(t *testing.T) {
			pidPath := filepath.Join(pidDir, fmt.Sprintf("shell-%d.pid", index))
			script := fmt.Sprintf(`setsid sh -c 'echo $$ > "$1"; exec sleep 60' sh %q &
i=0
while [ ! -s %q ] && [ $i -lt 200 ]; do sleep 0.01; i=$((i+1)); done
%s
`, pidPath, pidPath, tc.suffix)
			executor := &ShellExecutor{Client: &Client{Token: "jt"}, JobUser: user}
			job := &PickedJob{
				ID: int64(700 + index), Executor: "shell", JobToken: "jt",
				JobDefinition: model.JobDefinition{Executor: "shell", Script: script},
			}
			var completion Completion
			if tc.cancel {
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan Completion, 1)
				go func() { done <- executor.RunJob(ctx, job, workDir, 5*time.Second) }()
				_ = readJobPIDFile(t, pidPath)
				cancel()
				select {
				case completion = <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("canceled shell job did not return")
				}
			} else {
				timeout := tc.timeout
				if timeout == 0 {
					timeout = 5 * time.Second
				}
				completion = executor.RunJob(context.Background(), job, workDir, timeout)
			}
			if completion.Status != tc.wantStatus || (tc.wantCode != "" && (completion.Failure == nil || completion.Failure.Code != tc.wantCode)) {
				t.Fatalf("shell %s completion = %+v, want %s/%s", tc.name, completion, tc.wantStatus, tc.wantCode)
			}
			pid := readJobPIDFile(t, pidPath)
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			waitRootJobProcessGone(t, pid)
			if err := syscall.Kill(decoy.Process.Pid, 0); err != nil {
				t.Fatalf("same-user process not belonging to the job was killed: %v", err)
			}
		})
	}

	for index, tc := range []struct {
		name       string
		suffix     string
		wantStatus string
		wantCode   string
	}{
		{name: "passed", suffix: "exit 0", wantStatus: "passed"},
		{name: "failed", suffix: "exit 5", wantStatus: "failed", wantCode: "engine_exit_nonzero"},
	} {
		t.Run("engine "+tc.name, func(t *testing.T) {
			binDir := rootJobTempDir(t, 0o755)
			pidPath := filepath.Join(pidDir, fmt.Sprintf("engine-%d.pid", index))
			script := fmt.Sprintf(`#!/bin/sh
set -eu
out=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --out) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
run="$out/run"
mkdir -p "$run/parametron-record-package"
setsid sh -c 'echo $$ > "$1"; exec sleep 60' sh %q &
i=0
while [ ! -s %q ] && [ $i -lt 200 ]; do sleep 0.01; i=$((i+1)); done
printf '{"schemaVersion":"1.0","status":"success","artifacts":[]}\n' > "$run/prm.report.json"
printf '{"schemaVersion":"1.0","packageKey":"t","layoutVersion":"1.0","ownership":{"producer":"engine","localOutputEmitter":"engine","ingestionTarget":"pdm-server","durableStorageOwner":"pdm-server"},"records":[],"rawEvidence":[]}\n' > "$run/parametron-record-package/prm.record-package.json"
%s
`, pidPath, pidPath, tc.suffix)
			enginePath := filepath.Join(binDir, "fake-engine")
			if err := os.WriteFile(enginePath, []byte(script), 0o755); err != nil {
				t.Fatalf("write fake engine: %v", err)
			}
			uploadServer := rootJobUploadServer(t)
			executor := &EngineExecutor{
				EngineBin: enginePath,
				Client:    &Client{BaseURL: uploadServer.URL, HTTP: uploadServer.Client(), Token: "jt"},
				JobUser:   user,
			}
			job := &PickedJob{ID: int64(750 + index), Executor: "engine", JobToken: "jt"}
			completion := executor.RunJob(context.Background(), job, workDir, 5*time.Second)
			if completion.Status != tc.wantStatus || (tc.wantCode != "" && (completion.Failure == nil || completion.Failure.Code != tc.wantCode)) {
				t.Fatalf("engine %s completion = %+v, want %s/%s", tc.name, completion, tc.wantStatus, tc.wantCode)
			}
			pid := readJobPIDFile(t, pidPath)
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			waitRootJobProcessGone(t, pid)
			if err := syscall.Kill(decoy.Process.Pid, 0); err != nil {
				t.Fatalf("same-user process not belonging to the job was killed: %v", err)
			}
		})
	}
}
