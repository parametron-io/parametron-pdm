//go:build linux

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
	"sync"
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

func readProcPPID(t *testing.T, pid int) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "PPid:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if ppid, err := strconv.Atoi(fields[1]); err == nil {
					return ppid
				}
			}
		}
	}
	return 0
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

func rootTestTools(t *testing.T) (env, setsid, sh, sleep string) {
	t.Helper()
	lookup := func(name, fallback string) string {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
		return fallback
	}
	return lookup("env", "/usr/bin/env"), lookup("setsid", "/usr/bin/setsid"),
		lookup("sh", "/bin/sh"), lookup("sleep", "/bin/sleep")
}

// startOutsideTreeDecoy creates a job-user process whose parent is not this
// test process, so it is not below the runner in the process tree.
func startOutsideTreeDecoy(t *testing.T, user *jobUser) int {
	t.Helper()
	if err := setChildSubreaper(false); err != nil {
		t.Fatalf("disable child subreaper for decoy setup: %v", err)
	}
	_, setsid, sh, sleep := rootTestTools(t)
	pidDir := rootJobTempDir(t, 0o777)
	pidPath := filepath.Join(pidDir, "decoy.pid")
	script := fmt.Sprintf(`%s %s -c 'echo $$ > "$1"; exec %s 60' %s %q >/dev/null 2>&1 &
`, setsid, sh, sleep, sh, pidPath)
	helper := exec.Command(sh, "-c", script)
	helper.Env = []string{"PATH=/usr/bin:/bin"}
	helper.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{
		Uid: user.UID, Gid: user.GID, Groups: []uint32{},
	}}
	if err := helper.Run(); err != nil {
		t.Fatalf("start outside-tree decoy helper: %v", err)
	}
	pid := readJobPIDFile(t, pidPath)
	deadline := time.Now().Add(2 * time.Second)
	for {
		ppid := readProcPPID(t, pid)
		if ppid > 0 && ppid != os.Getpid() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("decoy process %d is still below runner pid %d", pid, os.Getpid())
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

func rootJobUploadServer(t *testing.T) (*httptest.Server, map[string][]byte) {
	t.Helper()
	var mu sync.Mutex
	uploaded := map[string][]byte{}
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
			data, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploaded[strings.TrimPrefix(r.URL.Path, "/upload/")] = data
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	return server, uploaded
}

func TestJobUserCleanupKillsSetsidDescendantsAndKeepsOtherSameUserProcesses(t *testing.T) {
	if !isRoot() {
		t.Skip("requires root to drop job privileges to --job-user")
	}
	user := rootTestJobUser(t)
	workDir := rootJobTempDir(t, 0o755)
	pidDir := rootJobTempDir(t, 0o777)
	decoyPID := startOutsideTreeDecoy(t, user)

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
			if err := syscall.Kill(decoyPID, 0); err != nil {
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
			uploadServer, _ := rootJobUploadServer(t)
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
			if err := syscall.Kill(decoyPID, 0); err != nil {
				t.Fatalf("same-user process not belonging to the job was killed: %v", err)
			}
		})
	}
}

func TestJobUserCleanupTreeHandlesEnvClearedAndDoubleFork(t *testing.T) {
	if !isRoot() {
		t.Skip("requires root to drop job privileges to --job-user")
	}
	user := rootTestJobUser(t)
	workDir := rootJobTempDir(t, 0o755)
	pidDir := rootJobTempDir(t, 0o777)
	envPath, setsidPath, shPath, sleepPath := rootTestTools(t)

	cases := []struct {
		name string
		body func(pidPath string) string
	}{
		{
			name: "env cleared with setsid",
			body: func(pidPath string) string {
				return fmt.Sprintf(`%s -i %s %s -c 'echo $$ > "$1"; exec %s 60' %s %q >/dev/null 2>&1 &
i=0
while [ ! -s %q ] && [ $i -lt 200 ]; do %s 0.01; i=$((i+1)); done
`, envPath, setsidPath, shPath, sleepPath, shPath, pidPath, pidPath, sleepPath)
			},
		},
		{
			name: "env cleared without setsid",
			body: func(pidPath string) string {
				return fmt.Sprintf(`%s -i %s 60 &
echo $! > %q
i=0
while [ ! -s %q ] && [ $i -lt 200 ]; do %s 0.01; i=$((i+1)); done
`, envPath, sleepPath, pidPath, pidPath, sleepPath)
			},
		},
		{
			name: "double fork",
			body: func(pidPath string) string {
				return fmt.Sprintf(`( %s -i %s %s -c 'echo $$ > "$1"; exec %s 60' %s %q >/dev/null 2>&1 & ) &
i=0
while [ ! -s %q ] && [ $i -lt 200 ]; do %s 0.01; i=$((i+1)); done
`, envPath, setsidPath, shPath, sleepPath, shPath, pidPath, pidPath, sleepPath)
			},
		},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pidPath := filepath.Join(pidDir, fmt.Sprintf("env-%d.pid", index))
			script := tc.body(pidPath) + "exit 0\n"
			executor := &ShellExecutor{Client: &Client{Token: "jt"}, JobUser: user}
			completion := executor.RunJob(context.Background(), &PickedJob{
				ID: int64(780 + index), Executor: "shell", JobToken: "jt",
				JobDefinition: model.JobDefinition{Executor: "shell", Script: script},
			}, workDir, 5*time.Second)
			if completion.Status != "passed" {
				t.Fatalf("%s completion = %+v, want passed", tc.name, completion)
			}
			pid := readJobPIDFile(t, pidPath)
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			waitRootJobProcessGone(t, pid)
		})
	}
}

func TestJobUserCleanupPreventsLeftoverEarlierJobFromChangingNextJobResult(t *testing.T) {
	if !isRoot() {
		t.Skip("requires root to drop job privileges to --job-user")
	}
	user := rootTestJobUser(t)
	workDir := rootJobTempDir(t, 0o755)
	pidDir := rootJobTempDir(t, 0o777)
	envPath, setsidPath, shPath, sleepPath := rootTestTools(t)
	uploadServer, uploaded := rootJobUploadServer(t)
	client := &Client{BaseURL: uploadServer.URL, HTTP: uploadServer.Client(), Token: "jt"}

	pidPath := filepath.Join(pidDir, "job-a.pid")
	jobBFile := filepath.Join(workDir, "jobs", "791", "workspace", "part.txt")
	scriptA := fmt.Sprintf(`( %s -i %s %s -c 'echo $$ > "$1"; while true; do if [ -f %q ]; then echo CHANGED-BY-JOB-A > %q; fi; %s 0.02; done' %s %q >/dev/null 2>&1 & ) &
i=0
while [ ! -s %q ] && [ $i -lt 200 ]; do %s 0.01; i=$((i+1)); done
%s 0.05
exit 0
`, envPath, setsidPath, shPath, jobBFile, jobBFile, sleepPath, shPath, pidPath, pidPath, sleepPath, sleepPath)
	executor := &ShellExecutor{Client: client, JobUser: user}
	completionA := executor.RunJob(context.Background(), &PickedJob{
		ID: 790, Executor: "shell", JobToken: "jt",
		JobDefinition: model.JobDefinition{Executor: "shell", Script: scriptA},
	}, workDir, 5*time.Second)
	if completionA.Status != "passed" {
		t.Fatalf("job A completion = %+v, want passed", completionA)
	}
	loopPID := readJobPIDFile(t, pidPath)
	t.Cleanup(func() { _ = syscall.Kill(loopPID, syscall.SIGKILL) })

	scriptB := fmt.Sprintf("printf good > part.txt\n%s 0.3\nexit 0\n", sleepPath)
	completionB := executor.RunJob(context.Background(), &PickedJob{
		ID: 791, Executor: "shell", JobToken: "jt",
		JobDefinition: model.JobDefinition{Executor: "shell", Script: scriptB, Artifacts: []string{"part.txt"}},
	}, workDir, 5*time.Second)
	if completionB.Status != "passed" || len(completionB.Artifacts) != 1 {
		t.Fatalf("job B completion = %+v, want passed with part.txt", completionB)
	}
	if data := uploaded[completionB.Artifacts[0].SHA256]; string(data) != "good" {
		t.Fatalf("job B uploaded artifact = %q, want %q", string(data), "good")
	}
	waitRootJobProcessGone(t, loopPID)
}
