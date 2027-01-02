package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/runner"
	"parametron/internal/pdm/service"
)

type heartbeatTestServer struct {
	server *httptest.Server

	mu             sync.Mutex
	heartbeats     []time.Time
	pickedAt       time.Time
	completedAt    time.Time
	pickCount      int
	completeStatus string
	failHeartbeat  bool
	jobID          int64
	script         string
}

func newHeartbeatTestServer(t *testing.T, script string, failHeartbeat bool) *heartbeatTestServer {
	t.Helper()
	state := &heartbeatTestServer{jobID: 11, script: script, failHeartbeat: failHeartbeat}
	state.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runner/register":
			_, _ = w.Write([]byte(`{"id":7,"name":"runner-heartbeat","status":"online"}`))
		case "/api/v1/runner/heartbeat":
			state.mu.Lock()
			state.heartbeats = append(state.heartbeats, time.Now())
			fail := state.failHeartbeat && !state.pickedAt.IsZero()
			state.mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"storage_failed","message":"heartbeat unavailable"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":7,"name":"runner-heartbeat","status":"online"}`))
		case "/api/v1/runner/tasks/pick":
			state.mu.Lock()
			state.pickCount++
			first := state.pickCount == 1
			if first {
				state.pickedAt = time.Now()
			}
			jobID := state.jobID
			script := state.script
			state.mu.Unlock()
			if !first {
				_, _ = w.Write([]byte(`{"job":null}`))
				return
			}
			payload := map[string]any{
				"id": jobID, "repo_id": 1, "commit_sha": strings.Repeat("a", 40),
				"executor": "shell",
				"job_definition": map[string]any{
					"executor": "shell", "script": script,
				},
				"job_token": "job-token",
				"workspace": map[string]any{"base_commit_sha": strings.Repeat("a", 40), "files": []any{}},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"job": payload})
		case "/api/v1/runner/jobs/11/complete":
			var completion runner.Completion
			_ = json.NewDecoder(r.Body).Decode(&completion)
			state.mu.Lock()
			state.completedAt = time.Now()
			state.completeStatus = completion.Status
			state.mu.Unlock()
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(state.server.Close)
	return state
}

func (s *heartbeatTestServer) heartbeatsDuringJob() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pickedAt.IsZero() || s.completedAt.IsZero() {
		return 0
	}
	count := 0
	for _, at := range s.heartbeats {
		if at.After(s.pickedAt) && at.Before(s.completedAt) {
			count++
		}
	}
	return count
}

func (s *heartbeatTestServer) heartbeatCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.heartbeats)
}

func (s *heartbeatTestServer) completed() (time.Time, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.completedAt, s.completeStatus
}

func heartbeatWorkerConfig(serverURL string, once bool) runner.Config {
	return runner.Config{
		PDMURL: serverURL, Token: "runner-token", Name: "runner-heartbeat", OS: "linux",
		EngineVersion: "dev", Adapters: []string{"freecad"}, Capabilities: []string{"shell"},
		LicenseSlots: 1, Scope: "global", EngineBin: "parametron", ShellInterpreter: "/bin/sh",
		ContainerRuntime: "docker", WorkDir: filepath.Dir(filepath.Join(".")),
		PollInterval: 15 * time.Millisecond, HeartbeatInterval: 40 * time.Millisecond,
		JobTimeout: 5 * time.Second, Once: once,
	}
}

func TestWorkerSendsHeartbeatsDuringJobInOnceAndLoopModes(t *testing.T) {
	for _, once := range []bool{true, false} {
		name := "loop"
		if once {
			name = "once"
		}
		t.Run(name, func(t *testing.T) {
			state := newHeartbeatTestServer(t, "sleep 0.35", false)
			cfg := heartbeatWorkerConfig(state.server.URL, once)
			cfg.WorkDir = filepath.Join(t.TempDir(), "work")
			if once {
				if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
					t.Fatalf("worker run: %v", err)
				}
				if count := state.heartbeatsDuringJob(); count < 3 {
					t.Fatalf("heartbeats during job = %d, want >= 3", count)
				}
				if _, status := state.completed(); status != "passed" {
					t.Fatalf("completion status = %q, want passed", status)
				}
				return
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- runner.NewWorker(cfg).Run(ctx) }()
			deadline := time.Now().Add(5 * time.Second)
			for {
				if completedAt, status := state.completed(); !completedAt.IsZero() {
					if status != "passed" {
						cancel()
						t.Fatalf("completion status = %q, want passed", status)
					}
					break
				}
				if time.Now().After(deadline) {
					cancel()
					t.Fatal("job did not complete in time")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if count := state.heartbeatsDuringJob(); count < 3 {
				cancel()
				t.Fatalf("heartbeats during job = %d, want >= 3", count)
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
			// A heartbeat that was already on its way when cancel() interrupted
			// it can still reach the fake server just after Run returns. Give it
			// one interval to arrive before taking the stopped baseline.
			time.Sleep(cfg.HeartbeatInterval)
			stoppedAt := state.heartbeatCount()
			time.Sleep(4 * cfg.HeartbeatInterval)
			if after := state.heartbeatCount(); after != stoppedAt {
				t.Fatalf("heartbeats continued after worker stopped: %d -> %d", stoppedAt, after)
			}
		})
	}
}

func TestWorkerFailedHeartbeatIsLoggedAndDoesNotEndJob(t *testing.T) {
	state := newHeartbeatTestServer(t, "sleep 0.3", true)
	cfg := heartbeatWorkerConfig(state.server.URL, true)
	cfg.WorkDir = filepath.Join(t.TempDir(), "work")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
		t.Fatalf("worker run with failing heartbeat: %v", err)
	}
	if count := state.heartbeatsDuringJob(); count < 2 {
		t.Fatalf("failed heartbeat attempts during job = %d, want >= 2", count)
	}
	if _, status := state.completed(); status != "passed" {
		t.Fatalf("completion status = %q, want passed despite failed heartbeats", status)
	}
	if !strings.Contains(logs.String(), "runner heartbeat failed") {
		t.Fatalf("failed heartbeat was not logged: %s", logs.String())
	}
}

func TestWorkerHeartbeatsPreventStaleRecoveryDuringLongJob(t *testing.T) {
	env := newPDMEnv(t)
	configureGenericTemplate(t, env, `  - name: shell-heartbeat
    workflow: shell
    script: |
      sleep 1
`, "heartbeat-stale-recovery")
	if err := env.service.ConfigureRunnerLifecycle(true, 120*time.Millisecond, 400*time.Millisecond, 10*time.Second, "requeue"); err != nil {
		t.Fatalf("ConfigureRunnerLifecycle: %v", err)
	}
	job := createGenericJob(t, env, "shell-heartbeat")
	cfg := workerConfig(env, writeFakeEngine(t), filepath.Join(t.TempDir(), "work"))
	cfg.Capabilities = []string{"shell"}
	cfg.Once = true
	cfg.PollInterval = 10 * time.Millisecond
	cfg.HeartbeatInterval = 20 * time.Millisecond
	cfg.JobTimeout = 5 * time.Second

	done := make(chan error, 1)
	go func() { done <- runner.NewWorker(cfg).Run(context.Background()) }()
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var status string
		if err := env.db.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id = ?`, job.ID).Scan(&status); err != nil {
			t.Fatalf("query job status: %v", err)
		}
		if status == string(model.JobRunning) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not reach running state, status=%q", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Sleep longer than runner_stale_after while the job is still running, then
	// run a recovery pass. Without in-job heartbeats the runner would be stale
	// and the job requeued with attempt_count incremented.
	time.Sleep(250 * time.Millisecond)
	recovery, err := env.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC(), IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
	})
	if err != nil {
		t.Fatalf("RunRecovery: %v", err)
	}
	if recovery.RunnersMarkedStale != 0 || recovery.JobsRequeued != 0 {
		t.Fatalf("recovery during heartbeating job = %+v, want no stale/requeued", recovery)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not finish long job")
	}
	result, err := env.service.GetJob(ctx, env.user, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if result.Status != model.JobPassed || result.AttemptCount != 0 {
		t.Fatalf("long job result status=%q attempt_count=%d, want passed/0", result.Status, result.AttemptCount)
	}
}
