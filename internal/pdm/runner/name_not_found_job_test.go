package runner_test

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"parametron/internal/pdm/runner"
)

type jobHeartbeatDNSTransport struct {
	base             http.RoundTripper
	failHeartbeat    *atomic.Bool
	heartbeatAttempt *atomic.Int32
}

func (t *jobHeartbeatDNSTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/api/v1/runner/heartbeat" {
		if t.heartbeatAttempt != nil {
			t.heartbeatAttempt.Add(1)
		}
		if t.failHeartbeat.Load() {
			return nil, &net.DNSError{Err: "no such host", Name: "pdm.acme.example", IsNotFound: true}
		}
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func TestNameNotFoundDoesNotInterruptRunningJob(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "job-finished")
	state := newHeartbeatTestServer(t, fmt.Sprintf("sleep 0.25\nprintf done > %q\n", marker), false)
	cfg := heartbeatWorkerConfig(state.server.URL, false)
	cfg.WorkDir = filepath.Join(t.TempDir(), "work")
	cfg.ExitOnNameNotFound = true
	cfg.HeartbeatInterval = 15 * time.Millisecond
	cfg.PollInterval = 15 * time.Millisecond

	var failHeartbeat atomic.Bool
	var heartbeatAttempts atomic.Int32
	rt := &jobHeartbeatDNSTransport{base: http.DefaultTransport, failHeartbeat: &failHeartbeat, heartbeatAttempt: &heartbeatAttempts}
	w := runner.NewWorker(cfg)
	w.Client.HTTP = &http.Client{Transport: rt}
	runner.SetNameNotFoundExitAfterForTest(w, 40*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for {
		state.mu.Lock()
		picked := !state.pickedAt.IsZero()
		state.mu.Unlock()
		if picked {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("job was not picked in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	failHeartbeat.Store(true)

	for {
		if completedAt, status := state.completed(); !completedAt.IsZero() {
			if status != "passed" {
				failHeartbeat.Store(false)
				cancel()
				<-done
				t.Fatalf("job completion status = %q, want passed", status)
			}
			break
		}
		if time.Now().After(deadline) {
			failHeartbeat.Store(false)
			cancel()
			t.Fatal("job did not complete in time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	data, err := os.ReadFile(marker)
	if err != nil || string(data) != "done" {
		failHeartbeat.Store(false)
		cancel()
		<-done
		t.Fatalf("job script did not finish while DNS failed: content=%q err=%v", data, err)
	}
	select {
	case err := <-done:
		t.Fatalf("runner exited during running job: %v", err)
	default:
	}
	failHeartbeat.Store(false)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("worker run after cancellation: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not stop after cancellation")
	}
	if heartbeatAttempts.Load() == 0 {
		t.Fatal("no heartbeat was attempted during the job")
	}
}
