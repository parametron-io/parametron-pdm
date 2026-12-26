package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/config"
)

func TestNewHTTPServerConfiguresTimeouts(t *testing.T) {
	cfg := config.Config{
		Addr:              "127.0.0.1:0",
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       17 * time.Second,
		WriteTimeout:      0,
		IdleTimeout:       73 * time.Second,
	}
	handler := http.NewServeMux()
	server := newHTTPServer(cfg, handler)
	if server.Addr != cfg.Addr || server.Handler != handler ||
		server.ReadHeaderTimeout != cfg.ReadHeaderTimeout || server.ReadTimeout != cfg.ReadTimeout ||
		server.WriteTimeout != cfg.WriteTimeout || server.IdleTimeout != cfg.IdleTimeout {
		t.Fatalf("newHTTPServer did not apply config: %+v", server)
	}
}

func TestServeHTTPServerGracefulShutdownWaitsForInFlightRequest(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("done"))
	})
	server := newHTTPServer(config.Config{Addr: listener.Addr().String(), ReadHeaderTimeout: time.Second}, handler)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	served := make(chan error, 1)
	go func() { served <- serveHTTPServer(ctx, server, listener, 2*time.Second, logger) }()

	client := &http.Client{Timeout: 5 * time.Second}
	type responseResult struct {
		status int
		body   string
		err    error
	}
	clientDone := make(chan responseResult, 1)
	go func() {
		resp, err := client.Get("http://" + listener.Addr().String() + "/slow")
		if err != nil {
			clientDone <- responseResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, readErr := io.ReadAll(resp.Body)
		clientDone <- responseResult{status: resp.StatusCode, body: string(body), err: readErr}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start in time")
	}
	cancel()
	select {
	case err := <-served:
		t.Fatalf("server returned before in-flight request completed: %v", err)
	case <-time.After(60 * time.Millisecond):
	}
	close(release)
	select {
	case result := <-clientDone:
		if result.err != nil || result.status != http.StatusOK || result.body != "done" {
			t.Fatalf("in-flight request result = %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight request did not complete")
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("graceful shutdown returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not stop after draining")
	}
}

func TestServeHTTPServerShutdownTimeoutReturnsError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	})
	server := newHTTPServer(config.Config{Addr: listener.Addr().String(), ReadHeaderTimeout: time.Second}, handler)
	ctx, cancel := context.WithCancel(context.Background())
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	served := make(chan error, 1)
	go func() { served <- serveHTTPServer(ctx, server, listener, 50*time.Millisecond, logger) }()
	clientDone := make(chan struct{})
	go func() {
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get("http://" + listener.Addr().String() + "/blocked")
		if err == nil {
			resp.Body.Close()
		}
		close(clientDone)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not start in time")
	}
	cancel()
	select {
	case err := <-served:
		if err == nil || !strings.Contains(err.Error(), "shutdown") {
			t.Fatalf("shutdown timeout error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not enforce shutdown timeout")
	}
	select {
	case <-clientDone:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked client did not exit after forced close")
	}
}
