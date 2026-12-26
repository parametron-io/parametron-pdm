package runner_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/runner"
)

func TestWorkerAdoptsPerRunnerCredentialAfterLegacyRegistration(t *testing.T) {
	var mu sync.Mutex
	authByPath := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authByPath[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runner/register":
			_, _ = w.Write([]byte(`{"id":7,"name":"runner-1","status":"online","runner_token":"pdp_runner_issued-token"}`))
		case "/api/v1/runner/heartbeat":
			_, _ = w.Write([]byte(`{"id":7,"name":"runner-1","status":"online"}`))
		case "/api/v1/runner/tasks/pick":
			_, _ = w.Write([]byte(`{"job":null}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	worker := runner.NewWorker(runner.Config{
		PDMURL: server.URL, Token: "shared-legacy-token", Name: "runner-1", OS: "linux",
		EngineVersion: "dev", Adapters: []string{"freecad"}, Capabilities: []string{"engine"},
		LicenseSlots: 1, Scope: "global", EngineBin: "parametron", ShellInterpreter: "/bin/sh",
		ContainerRuntime: "docker", WorkDir: t.TempDir(), PollInterval: time.Hour,
		HeartbeatInterval: time.Hour, JobTimeout: time.Minute, Once: true,
	})
	if err := worker.Run(context.Background()); err != nil {
		t.Fatalf("Worker.Run: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if authByPath["/api/v1/runner/register"] != "Bearer shared-legacy-token" {
		t.Fatalf("register auth = %q", authByPath["/api/v1/runner/register"])
	}
	for _, path := range []string{"/api/v1/runner/heartbeat", "/api/v1/runner/tasks/pick"} {
		if authByPath[path] != "Bearer pdp_runner_issued-token" {
			t.Fatalf("%s auth = %q, want per-runner credential", path, authByPath[path])
		}
	}
}
