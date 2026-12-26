package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/config"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/objstore/s3test"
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

func TestNewObjectStoreBuildsLocalAndS3Adapters(t *testing.T) {
	dir := t.TempDir()
	localDir := filepath.Join(dir, "objects")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatalf("mkdir objects: %v", err)
	}
	localStore, localSigner, err := newObjectStore(config.Config{ObjectStoreBackend: "local"}, localDir)
	if err != nil || localStore == nil || localSigner != nil {
		t.Fatalf("local newObjectStore = %v signer=%v err=%v", localStore, localSigner, err)
	}
	if checker, ok := localStore.(objstore.HealthChecker); !ok || checker.Check(context.Background()) != nil {
		t.Fatalf("local object store health check failed")
	}

	fake := s3test.New()
	defer fake.Close()
	cfg := config.Config{
		ObjectStoreBackend: "s3", S3Endpoint: fake.URL(), S3Bucket: "pdm-objects",
		S3Region: "us-east-1", S3AccessKeyID: "test-access", S3SecretAccessKey: "test-secret",
		S3PathStyle: true, S3UseTLS: false, S3Timeout: 5 * time.Second, S3Retries: 0,
		S3PresignTTL: 5 * time.Minute,
	}
	s3Store, s3Signer, err := newObjectStore(cfg, localDir)
	if err != nil || s3Store == nil || s3Signer == nil {
		t.Fatalf("s3 newObjectStore = %v signer=%v err=%v", s3Store, s3Signer, err)
	}
	if checker, ok := s3Store.(objstore.HealthChecker); !ok || checker.Check(context.Background()) != nil {
		t.Fatalf("s3 object store health check failed")
	}
	sum := sha256.Sum256([]byte("main object"))
	digest := hex.EncodeToString(sum[:])
	url, _, err := s3Signer.PresignedURL("GET", digest, time.Now().UTC())
	if err != nil || !strings.HasPrefix(url, fake.URL()+"/pdm-objects/") || !strings.Contains(url, "X-Amz-Signature=") {
		t.Fatalf("s3 presigned URL = %q err=%v", url, err)
	}
	if _, _, err := newObjectStore(config.Config{ObjectStoreBackend: "unknown"}, localDir); err == nil {
		t.Fatal("expected unsupported backend error")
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
