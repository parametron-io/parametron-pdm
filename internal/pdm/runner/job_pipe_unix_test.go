//go:build unix

package runner_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/runner"
)

func writeNamedPipeEngine(t *testing.T, body string) string {
	t.Helper()
	script := `#!/bin/sh
set -eu
out=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --out) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
run="$out/run"
mkdir -p "$run/products" "$run/parametron-record-package/records" "$run/parametron-record-package/raw"
` + body + "\n"
	path := filepath.Join(t.TempDir(), "fake-engine")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake engine: %v", err)
	}
	return path
}

func namedPipeUploadServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/objects") {
			var req struct {
				SHA256    string `json:"sha256"`
				SizeBytes int64  `json:"size_bytes"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			_ = json.NewEncoder(w).Encode(runner.UploadTarget{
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

func runJobWithDeadline(t *testing.T, name string, deadline time.Duration, run func() runner.Completion) (runner.Completion, time.Duration) {
	t.Helper()
	started := time.Now()
	done := make(chan runner.Completion, 1)
	go func() { done <- run() }()
	select {
	case completion := <-done:
		return completion, time.Since(started)
	case <-time.After(deadline):
		t.Fatalf("%s job hung for more than %v", name, deadline)
		return runner.Completion{}, 0
	}
}

func assertNextShellJobPasses(t *testing.T, workDir string, id int64) {
	t.Helper()
	executor := &runner.ShellExecutor{Client: &runner.Client{Token: "jt"}}
	completion, _ := runJobWithDeadline(t, "next shell job", 2*time.Second, func() runner.Completion {
		return executor.RunJob(context.Background(), &runner.PickedJob{
			ID: id, Executor: "shell", JobToken: "jt",
			JobDefinition: model.JobDefinition{Executor: "shell", Script: "printf next"},
		}, workDir, 5*time.Second)
	})
	if completion.Status != "passed" {
		t.Fatalf("next shell job = %+v, want passed", completion)
	}
}

func TestNamedPipeJobOutputsFailQuicklyAndNextJobRuns(t *testing.T) {
	const validReport = `printf '{"schemaVersion":"1.0","status":"success","artifacts":[{"productId":"P","type":"step","filename":"out.step","path":"products/out.step"}]}\n' > "$run/prm.report.json"`
	const validArtifact = `printf 'step' > "$run/products/out.step"`
	const validRecord = `printf '{"family":"execution","version":"1.0","recordKey":"k","identity":{"ID":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Algorithm":"sha256-canonical-json-v1","Family":"execution","Version":"1.0"},"provenance":{},"execution":{"outcome":"succeeded"},"jobs":[],"relatedRecords":{}}\n' > "$run/parametron-record-package/records/exec.json"`
	const validManifest = `printf '{"schemaVersion":"1.0","packageKey":"t","layoutVersion":"1.0","ownership":{"producer":"engine","localOutputEmitter":"engine","ingestionTarget":"pdm-server","durableStorageOwner":"pdm-server"},"records":[{"family":"execution","contractPath":"records/exec.json","recordKey":"k","identityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],"rawEvidence":[]}\n' > "$run/parametron-record-package/prm.record-package.json"`

	cases := []struct {
		name        string
		executor    string
		jobID       int64
		buildJob    func(t *testing.T, server *httptest.Server) (*runner.EngineExecutor, *runner.ShellExecutor, *runner.PickedJob, string)
		wantCode    string
		wantMessage string
		needsServer bool
	}{
		{
			name: "engine report named pipe", executor: "engine", jobID: 601, wantCode: "invalid_engine_output", wantMessage: "not a regular file",
			buildJob: func(t *testing.T, server *httptest.Server) (*runner.EngineExecutor, *runner.ShellExecutor, *runner.PickedJob, string) {
				bin := writeNamedPipeEngine(t, `mkfifo "$run/prm.report.json"`)
				return &runner.EngineExecutor{EngineBin: bin, Client: &runner.Client{Token: "jt"}}, nil,
					&runner.PickedJob{ID: 601, Executor: "engine", JobToken: "jt"}, t.TempDir()
			},
		},
		{
			name: "engine record package manifest named pipe", executor: "engine", jobID: 602, wantCode: "invalid_engine_output", wantMessage: "manifest is missing or invalid",
			buildJob: func(t *testing.T, server *httptest.Server) (*runner.EngineExecutor, *runner.ShellExecutor, *runner.PickedJob, string) {
				body := validReport + "\n" + validArtifact + "\n" + validRecord + "\nmkfifo \"$run/parametron-record-package/prm.record-package.json\""
				bin := writeNamedPipeEngine(t, body)
				return &runner.EngineExecutor{EngineBin: bin, Client: &runner.Client{Token: "jt"}}, nil,
					&runner.PickedJob{ID: 602, Executor: "engine", JobToken: "jt"}, t.TempDir()
			},
		},
		{
			name: "engine record package file named pipe", executor: "engine", jobID: 603, wantCode: "invalid_engine_output", wantMessage: "missing or invalid", needsServer: true,
			buildJob: func(t *testing.T, server *httptest.Server) (*runner.EngineExecutor, *runner.ShellExecutor, *runner.PickedJob, string) {
				body := validReport + "\n" + validArtifact + "\n" + validManifest + "\nmkfifo \"$run/parametron-record-package/records/exec.json\""
				bin := writeNamedPipeEngine(t, body)
				return &runner.EngineExecutor{EngineBin: bin, Client: &runner.Client{BaseURL: server.URL, HTTP: server.Client(), Token: "jt"}}, nil,
					&runner.PickedJob{ID: 603, Executor: "engine", JobToken: "jt"}, t.TempDir()
			},
		},
		{
			name: "engine artifact named pipe", executor: "engine", jobID: 604, wantCode: "artifact_invalid", wantMessage: "invalid or escapes",
			buildJob: func(t *testing.T, server *httptest.Server) (*runner.EngineExecutor, *runner.ShellExecutor, *runner.PickedJob, string) {
				body := validReport + "\n" + validRecord + "\n" + validManifest + "\nmkfifo \"$run/products/out.step\""
				bin := writeNamedPipeEngine(t, body)
				return &runner.EngineExecutor{EngineBin: bin, Client: &runner.Client{Token: "jt"}}, nil,
					&runner.PickedJob{ID: 604, Executor: "engine", JobToken: "jt"}, t.TempDir()
			},
		},
		{
			name: "shell artifact named pipe", executor: "shell", jobID: 605, wantCode: "artifact_invalid", wantMessage: "not a regular file",
			buildJob: func(t *testing.T, server *httptest.Server) (*runner.EngineExecutor, *runner.ShellExecutor, *runner.PickedJob, string) {
				return nil, &runner.ShellExecutor{Client: &runner.Client{Token: "jt"}},
					&runner.PickedJob{
						ID: 605, Executor: "shell", JobToken: "jt",
						JobDefinition: model.JobDefinition{
							Executor: "shell", Script: "mkfifo out.txt", Artifacts: []string{"out.txt"},
						},
					}, t.TempDir()
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var server *httptest.Server
			if tc.needsServer {
				server = namedPipeUploadServer(t)
			}
			engineExec, shellExec, job, workDir := tc.buildJob(t, server)
			completion, elapsed := runJobWithDeadline(t, tc.name, 2*time.Second, func() runner.Completion {
				if engineExec != nil {
					return engineExec.RunJob(context.Background(), job, workDir, 5*time.Second)
				}
				return shellExec.RunJob(context.Background(), job, workDir, 5*time.Second)
			})
			if elapsed > 2*time.Second {
				t.Fatalf("%s took %v, want quick failure", tc.name, elapsed)
			}
			if completion.Status != "failed" || completion.Failure == nil || completion.Failure.Code != tc.wantCode {
				t.Fatalf("%s completion = %+v failure=%+v, want failed/%s", tc.name, completion, completion.Failure, tc.wantCode)
			}
			if !strings.Contains(completion.Failure.Message, tc.wantMessage) {
				t.Fatalf("%s failure message = %q, want substring %q", tc.name, completion.Failure.Message, tc.wantMessage)
			}
			assertNextShellJobPasses(t, workDir, tc.jobID+100)
		})
	}
}
