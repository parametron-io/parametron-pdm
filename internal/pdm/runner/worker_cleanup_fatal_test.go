package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestCompleteJobStopsRunnerAfterJobProcessCleanupFailure(t *testing.T) {
	var completed atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/runner/jobs/41/complete" {
			completed.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":41}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	worker := &Worker{
		Config:   Config{usesJoinMode: true},
		Client:   &Client{BaseURL: server.URL, Token: "runner-token", HTTP: server.Client()},
		Executor: &EngineExecutor{JobUser: &jobUser{Username: "job", UID: 12345, GID: 12345}},
	}
	completion := Completion{
		Status:  "failed",
		Failure: &Failure{Code: "job_process_cleanup_failed", Message: "job processes remained"},
	}
	err := worker.completeJob(context.Background(), &PickedJob{ID: 41, JobToken: "job-token"}, completion)
	if !errors.Is(err, errJobProcessCleanupFatal) {
		t.Fatalf("completeJob error = %v, want fatal cleanup error", err)
	}
	if completed.Load() != 1 {
		t.Fatalf("completion requests = %d, want 1", completed.Load())
	}

	// Without join mode + active job user the same completion is not fatal.
	worker.Config.usesJoinMode = false
	if err := worker.completeJob(context.Background(), &PickedJob{ID: 41, JobToken: "job-token"}, completion); err != nil {
		t.Fatalf("legacy cleanup failure completeJob error = %v, want nil", err)
	}
}
