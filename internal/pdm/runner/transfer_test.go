package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"parametron/internal/pdm/model"
)

func transferSHA(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func assertNoDownloadTempFiles(t *testing.T, directory string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("ReadDir(%s): %v", directory, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".parametron-download-") {
			t.Fatalf("leftover download temporary file: %s", entry.Name())
		}
	}
}

func scopeClient(server *httptest.Server) *Client {
	return &Client{
		BaseURL:             server.URL,
		HTTP:                server.Client(),
		transferRetryDelays: []time.Duration{5 * time.Millisecond, 10 * time.Millisecond},
	}
}

func TestDownloadStreamsVerifiesSizeSHAAndCleansTemporaryFiles(t *testing.T) {
	content := bytes.Repeat([]byte("small-download-block-"), 512)
	digest := transferSHA(content)

	cases := []struct {
		name        string
		serve       func(http.ResponseWriter, *http.Request)
		expectError func(error) bool
		attempts    int32
	}{
		{
			name: "correct",
			serve: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(content)))
				_, _ = w.Write(content)
			},
			attempts: 1,
		},
		{
			name: "wrong size declared",
			serve: func(w http.ResponseWriter, r *http.Request) {
				short := content[:len(content)-1]
				w.Header().Set("Content-Length", strconv.Itoa(len(short)))
				_, _ = w.Write(short)
			},
			expectError: func(err error) bool { return errors.Is(err, errTransferSizeMismatch) },
			attempts:    3,
		},
		{
			name: "truncated body",
			serve: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(content)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(content[:len(content)/2])
			},
			expectError: func(err error) bool { return err != nil },
			attempts:    3,
		},
		{
			name: "wrong sha256",
			serve: func(w http.ResponseWriter, r *http.Request) {
				wrong := append([]byte(nil), content...)
				wrong[0] ^= 0xff
				w.Header().Set("Content-Length", strconv.Itoa(len(wrong)))
				_, _ = w.Write(wrong)
			},
			expectError: func(err error) bool { return errors.Is(err, errTransferDigestMismatch) },
			attempts:    3,
		},
		{
			name: "too many bytes chunked",
			serve: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				_, _ = w.Write(append(append([]byte(nil), content...), 'x'))
			},
			expectError: func(err error) bool { return errors.Is(err, errTransferTooManyBytes) },
			attempts:    3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				tc.serve(w, r)
			}))
			defer server.Close()
			workspace := t.TempDir()
			destination := filepath.Join(workspace, "docs", "file.bin")
			err := scopeClient(server).DownloadFileToFile(context.Background(), "/file", destination, digest, int64(len(content)))
			if calls.Load() != tc.attempts {
				t.Fatalf("download attempts = %d, want %d (err=%v)", calls.Load(), tc.attempts, err)
			}
			if tc.name == "correct" {
				if err != nil {
					t.Fatalf("DownloadFileToFile: %v", err)
				}
				got, readErr := os.ReadFile(destination)
				if readErr != nil || !bytes.Equal(got, content) {
					t.Fatalf("downloaded content mismatch err=%v len=%d", readErr, len(got))
				}
			} else {
				if err == nil || (tc.expectError != nil && !tc.expectError(err)) {
					t.Fatalf("download error = %v (want match=%v)", err, tc.expectError != nil)
				}
				if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
					t.Fatalf("failed download left destination: %v", statErr)
				}
			}
			assertNoDownloadTempFiles(t, filepath.Dir(destination))
		})
	}
}

func TestDownloadRetriesBrokenConnectionSecondTime(t *testing.T) {
	content := bytes.Repeat([]byte("retry-download-"), 1024)
	digest := transferSHA(content)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("response writer does not support hijacking")
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Fatalf("hijack: %v", err)
			}
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(content))
			_, _ = conn.Write(content[:len(content)/2])
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		_, _ = w.Write(content)
	}))
	defer server.Close()
	destination := filepath.Join(t.TempDir(), "file.bin")
	if err := scopeClient(server).DownloadFileToFile(context.Background(), "/retry", destination, digest, int64(len(content))); err != nil {
		t.Fatalf("DownloadFileToFile after retry: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("download attempts = %d, want 2", calls.Load())
	}
	got, err := os.ReadFile(destination)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("downloaded content mismatch err=%v", err)
	}
	assertNoDownloadTempFiles(t, filepath.Dir(destination))
}

func TestDownloadIdleTimeoutUsesShortLimitAndRetries(t *testing.T) {
	content := []byte("idle-timeout-download-content")
	digest := transferSHA(content)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		_, _ = w.Write(content)
	}))
	defer server.Close()
	client := scopeClient(server)
	client.TransferIdleTimeout = 40 * time.Millisecond
	workspace := t.TempDir()
	destination := filepath.Join(workspace, "file.bin")
	started := time.Now()
	if err := client.DownloadFileToFile(context.Background(), "/idle", destination, digest, int64(len(content))); err != nil {
		t.Fatalf("idle retry download: %v", err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatalf("idle retry took too long: %v", time.Since(started))
	}
	if calls.Load() != 2 {
		t.Fatalf("idle retry attempts = %d, want 2", calls.Load())
	}
	got, _ := os.ReadFile(destination)
	if !bytes.Equal(got, content) {
		t.Fatalf("idle retry content = %q", got)
	}
	assertNoDownloadTempFiles(t, workspace)

	// A server that never sends data fails after three idle attempts.
	var alwaysCalls atomic.Int32
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		alwaysCalls.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer stalled.Close()
	stalledClient := scopeClient(stalled)
	stalledClient.TransferIdleTimeout = 25 * time.Millisecond
	err := stalledClient.DownloadFileToFile(context.Background(), "/idle", filepath.Join(t.TempDir(), "file.bin"), digest, int64(len(content)))
	if !errors.Is(err, errTransferIdleTimeout) {
		t.Fatalf("always-idle error = %v, want idle timeout", err)
	}
	if alwaysCalls.Load() != 3 {
		t.Fatalf("always-idle attempts = %d, want 3", alwaysCalls.Load())
	}
}

func TestDownloadCancelStopsAndCleansTemporaryFiles(t *testing.T) {
	content := bytes.Repeat([]byte("cancel-download-"), 1024)
	digest := transferSHA(content)
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(started)
		for {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Millisecond):
				if _, err := w.Write(content[:1024]); err != nil {
					return
				}
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			}
		}
	}))
	defer server.Close()
	go func() { <-started; _ = release }()
	ctx, cancel := context.WithCancel(context.Background())
	workspace := t.TempDir()
	destination := filepath.Join(workspace, "file.bin")
	done := make(chan error, 1)
	go func() {
		done <- scopeClient(server).DownloadFileToFile(ctx, "/cancel", destination, digest, int64(len(content)))
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("download did not start")
	}
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel download error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("download did not stop after cancel")
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("canceled download left destination: %v", err)
	}
	assertNoDownloadTempFiles(t, workspace)
}

func TestDownloadRespectsContextDeadlineAndCleansTemporaryFiles(t *testing.T) {
	content := bytes.Repeat([]byte("deadline-download-"), 4096)
	digest := transferSHA(content)
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(content)))
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(started)
		for {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
				if _, err := w.Write(content[:1024]); err != nil {
					return
				}
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			}
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	workspace := t.TempDir()
	destination := filepath.Join(workspace, "file.bin")
	done := make(chan error, 1)
	go func() {
		done <- scopeClient(server).DownloadFileToFile(ctx, "/deadline", destination, digest, int64(len(content)))
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("download did not start")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline download error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("download did not stop at context deadline")
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("deadline download left destination: %v", err)
	}
	assertNoDownloadTempFiles(t, workspace)
}

func TestDownloadRefusedRequestIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"invalid_presigned_url","message":"presigned URL is invalid or expired"}}`))
	}))
	defer server.Close()
	destination := filepath.Join(t.TempDir(), "file.bin")
	err := scopeClient(server).DownloadFileToFile(context.Background(), "/expired", destination, transferSHA([]byte("x")), 1)
	if err == nil {
		t.Fatal("expected expired URL error")
	}
	if calls.Load() != 1 {
		t.Fatalf("expired download attempts = %d, want 1", calls.Load())
	}
	if _, statErr := os.Stat(destination); !os.IsNotExist(statErr) {
		t.Fatalf("expired download left destination: %v", statErr)
	}
	assertNoDownloadTempFiles(t, filepath.Dir(destination))
}

func TestUploadFileStreamsExactContentLengthAndRetries(t *testing.T) {
	content := bytes.Repeat([]byte("upload-stream-block-"), 2048)
	digest := transferSHA(content)

	t.Run("success exact content length", func(t *testing.T) {
		workspace := t.TempDir()
		sourcePath := filepath.Join(workspace, "artifact.bin")
		if err := os.WriteFile(sourcePath, content, 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
		source, err := PrepareUploadFile(sourcePath)
		if err != nil {
			t.Fatalf("PrepareUploadFile: %v", err)
		}
		if source.SHA256 != digest || source.SizeBytes != int64(len(content)) {
			t.Fatalf("source digest/size = %s/%d, want %s/%d", source.SHA256, source.SizeBytes, digest, len(content))
		}
		var received []byte
		var contentLengthHeader int64 = -1
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			contentLengthHeader = r.ContentLength
			received, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		if err := scopeClient(server).UploadFile(context.Background(), "/put", source); err != nil {
			t.Fatalf("UploadFile: %v", err)
		}
		if contentLengthHeader != int64(len(content)) || !bytes.Equal(received, content) {
			t.Fatalf("uploaded content-length=%d len=%d match=%v", contentLengthHeader, len(received), bytes.Equal(received, content))
		}
	})

	t.Run("broken connection retries from beginning", func(t *testing.T) {
		workspace := t.TempDir()
		sourcePath := filepath.Join(workspace, "artifact.bin")
		if err := os.WriteFile(sourcePath, content, 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
		source, err := PrepareUploadFile(sourcePath)
		if err != nil {
			t.Fatalf("PrepareUploadFile: %v", err)
		}
		var calls atomic.Int32
		var received []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				hijacker, ok := w.(http.Hijacker)
				if !ok {
					t.Fatal("response writer does not support hijacking")
				}
				conn, _, err := hijacker.Hijack()
				if err != nil {
					t.Fatalf("hijack: %v", err)
				}
				_ = conn.Close()
				return
			}
			received, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		if err := scopeClient(server).UploadFile(context.Background(), "/put", source); err != nil {
			t.Fatalf("UploadFile retry: %v", err)
		}
		if calls.Load() != 2 || !bytes.Equal(received, content) {
			t.Fatalf("upload attempts=%d len=%d match=%v", calls.Load(), len(received), bytes.Equal(received, content))
		}
	})

	t.Run("refused not retried", func(t *testing.T) {
		workspace := t.TempDir()
		sourcePath := filepath.Join(workspace, "artifact.bin")
		if err := os.WriteFile(sourcePath, content, 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
		source, _ := PrepareUploadFile(sourcePath)
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer server.Close()
		err := scopeClient(server).UploadFile(context.Background(), "/put", source)
		if err == nil {
			t.Fatal("expected refused upload error")
		}
		if calls.Load() != 1 {
			t.Fatalf("refused upload attempts = %d, want 1", calls.Load())
		}
	})

	t.Run("idle upload timeout retries", func(t *testing.T) {
		workspace := t.TempDir()
		sourcePath := filepath.Join(workspace, "artifact.bin")
		if err := os.WriteFile(sourcePath, content, 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
		source, _ := PrepareUploadFile(sourcePath)
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				time.Sleep(250 * time.Millisecond)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		client := scopeClient(server)
		client.TransferIdleTimeout = 40 * time.Millisecond
		started := time.Now()
		if err := client.UploadFile(context.Background(), "/put", source); err != nil {
			t.Fatalf("idle upload retry: %v", err)
		}
		if calls.Load() != 2 || time.Since(started) > 2*time.Second {
			t.Fatalf("idle upload attempts=%d elapsed=%v", calls.Load(), time.Since(started))
		}
	})

	t.Run("file changed between preparation and upload fails without request", func(t *testing.T) {
		workspace := t.TempDir()
		sourcePath := filepath.Join(workspace, "artifact.bin")
		if err := os.WriteFile(sourcePath, content, 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
		source, err := PrepareUploadFile(sourcePath)
		if err != nil {
			t.Fatalf("PrepareUploadFile: %v", err)
		}
		changed := append([]byte(nil), content...)
		changed[len(changed)/2] ^= 0xff
		if err := os.WriteFile(sourcePath, changed, 0o644); err != nil {
			t.Fatalf("modify source: %v", err)
		}
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		err = scopeClient(server).UploadFile(context.Background(), "/put", source)
		if !errors.Is(err, errTransferFileChanged) {
			t.Fatalf("changed-file upload error = %v, want file changed", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("changed-file upload sent %d requests, want 0", calls.Load())
		}
	})

	t.Run("cancel upload stops", func(t *testing.T) {
		workspace := t.TempDir()
		sourcePath := filepath.Join(workspace, "large.bin")
		large := bytes.Repeat([]byte("cancel-upload-block-"), 256*1024) // ~5 MiB
		if err := os.WriteFile(sourcePath, large, 0o644); err != nil {
			t.Fatalf("write large source: %v", err)
		}
		source, err := PrepareUploadFile(sourcePath)
		if err != nil {
			t.Fatalf("PrepareUploadFile: %v", err)
		}
		started := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Second):
				return
			}
		}))
		defer server.Close()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- scopeClient(server).UploadFile(ctx, "/put", source) }()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("upload did not start")
		}
		time.Sleep(20 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel upload error = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("upload did not stop after cancel")
		}
	})
}

func TestTransferRetryWaitsAndStopsOnCancel(t *testing.T) {
	if len(defaultTransferRetryDelays) != 2 ||
		defaultTransferRetryDelays[0] != 1*time.Second ||
		defaultTransferRetryDelays[1] != 3*time.Second {
		t.Fatalf("defaultTransferRetryDelays = %v, want [1s 3s]", defaultTransferRetryDelays)
	}

	firstDelay := 40 * time.Millisecond
	secondDelay := 100 * time.Millisecond
	content := []byte("retry-backoff-content")
	digest := transferSHA(content)

	t.Run("download waits before second and third attempts", func(t *testing.T) {
		var mu sync.Mutex
		var times []time.Time
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			times = append(times, time.Now())
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()
		client := &Client{
			BaseURL:             server.URL,
			HTTP:                server.Client(),
			transferRetryDelays: []time.Duration{firstDelay, secondDelay},
		}
		err := client.DownloadFileToFile(context.Background(), "/fail", filepath.Join(t.TempDir(), "file.bin"), digest, int64(len(content)))
		if err == nil {
			t.Fatal("expected download error after retries")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(times) != 3 {
			t.Fatalf("attempts = %d, want 3", len(times))
		}
		if gap := times[1].Sub(times[0]); gap < firstDelay {
			t.Fatalf("gap before 2nd attempt = %v, want >= %v", gap, firstDelay)
		}
		if gap := times[2].Sub(times[1]); gap < secondDelay {
			t.Fatalf("gap before 3rd attempt = %v, want >= %v", gap, secondDelay)
		}
	})

	t.Run("upload waits before second and third attempts", func(t *testing.T) {
		sourcePath := filepath.Join(t.TempDir(), "artifact.bin")
		if err := os.WriteFile(sourcePath, content, 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
		source, err := PrepareUploadFile(sourcePath)
		if err != nil {
			t.Fatalf("PrepareUploadFile: %v", err)
		}
		var mu sync.Mutex
		var times []time.Time
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			mu.Lock()
			times = append(times, time.Now())
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer server.Close()
		client := &Client{
			BaseURL:             server.URL,
			HTTP:                server.Client(),
			transferRetryDelays: []time.Duration{firstDelay, secondDelay},
		}
		err = client.UploadFile(context.Background(), "/fail", source)
		if err == nil {
			t.Fatal("expected upload error after retries")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(times) != 3 {
			t.Fatalf("attempts = %d, want 3", len(times))
		}
		if gap := times[1].Sub(times[0]); gap < firstDelay {
			t.Fatalf("gap before 2nd attempt = %v, want >= %v", gap, firstDelay)
		}
		if gap := times[2].Sub(times[1]); gap < secondDelay {
			t.Fatalf("gap before 3rd attempt = %v, want >= %v", gap, secondDelay)
		}
	})

	t.Run("cancel during download retry wait stops immediately", func(t *testing.T) {
		var calls atomic.Int32
		firstAttemptDone := make(chan struct{}, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			select {
			case firstAttemptDone <- struct{}{}:
			default:
			}
		}))
		defer server.Close()
		client := &Client{
			BaseURL:             server.URL,
			HTTP:                server.Client(),
			transferRetryDelays: []time.Duration{5 * time.Second, 5 * time.Second},
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		started := time.Now()
		go func() {
			done <- client.DownloadFileToFile(ctx, "/fail", filepath.Join(t.TempDir(), "file.bin"), digest, int64(len(content)))
		}()
		select {
		case <-firstAttemptDone:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("first download attempt did not run")
		}
		time.Sleep(15 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("download retry wait did not stop on cancel")
		}
		if elapsed := time.Since(started); elapsed > 1*time.Second {
			t.Fatalf("cancel during wait took %v", elapsed)
		}
		if calls.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", calls.Load())
		}
	})

	t.Run("cancel during upload retry wait stops immediately", func(t *testing.T) {
		sourcePath := filepath.Join(t.TempDir(), "artifact.bin")
		if err := os.WriteFile(sourcePath, content, 0o644); err != nil {
			t.Fatalf("write source: %v", err)
		}
		source, err := PrepareUploadFile(sourcePath)
		if err != nil {
			t.Fatalf("PrepareUploadFile: %v", err)
		}
		var calls atomic.Int32
		firstAttemptDone := make(chan struct{}, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			calls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			select {
			case firstAttemptDone <- struct{}{}:
			default:
			}
		}))
		defer server.Close()
		client := &Client{
			BaseURL:             server.URL,
			HTTP:                server.Client(),
			transferRetryDelays: []time.Duration{5 * time.Second, 5 * time.Second},
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		started := time.Now()
		go func() {
			done <- client.UploadFile(ctx, "/fail", source)
		}()
		select {
		case <-firstAttemptDone:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("first upload attempt did not run")
		}
		time.Sleep(15 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("upload retry wait did not stop on cancel")
		}
		if elapsed := time.Since(started); elapsed > 1*time.Second {
			t.Fatalf("cancel during wait took %v", elapsed)
		}
		if calls.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", calls.Load())
		}
	})
}

type staticContainerRuntime struct {
	run func(ctx context.Context, request ContainerExecutionRequest, stdout, stderr io.Writer) (int, error)
}

func (r staticContainerRuntime) Run(ctx context.Context, request ContainerExecutionRequest, stdout, stderr io.Writer) (int, error) {
	return r.run(ctx, request, stdout, stderr)
}

func TestExecutorsDoNotApplyJobTimeoutToTransfers(t *testing.T) {
	input := []byte("slow-transfer-workspace-input")
	inputDigest := transferSHA(input)
	const jobTimeout = 80 * time.Millisecond
	const transferDelay = 160 * time.Millisecond

	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/workspace/input":
			w.Header().Set("Content-Length", strconv.Itoa(len(input)))
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			time.Sleep(transferDelay)
			_, _ = w.Write(input)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/objects"):
			var req struct {
				SHA256    string `json:"sha256"`
				SizeBytes int64  `json:"size_bytes"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(UploadTarget{
				SHA256:    req.SHA256,
				SizeBytes: req.SizeBytes,
				UploadURL: server.URL + "/upload/" + req.SHA256,
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/upload/"):
			time.Sleep(transferDelay)
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := &Client{
		BaseURL:             server.URL,
		HTTP:                server.Client(),
		TransferIdleTimeout: 5 * time.Second,
		transferRetryDelays: []time.Duration{5 * time.Millisecond, 10 * time.Millisecond},
	}
	workspaceFiles := []WorkspaceFile{
		{Path: "input.txt", SHA256: inputDigest, SizeBytes: int64(len(input)), DownloadURL: server.URL + "/workspace/input"},
	}

	t.Run("engine executor", func(t *testing.T) {
		scriptPath := filepath.Join(t.TempDir(), "fake-engine.sh")
		script := `#!/bin/sh
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--out" ]; then
    out="$2"
    shift 2
  else
    shift
  fi
done
mkdir -p "$out/parametron-record-package"
printf 'engine-artifact' > "$out/artifact.txt"
printf '{"status":"success","artifacts":[{"productId":"p1","type":"step","filename":"artifact.txt","path":"artifact.txt"}]}' > "$out/prm.report.json"
printf '{"records":[],"artifacts":[],"rawEvidence":[]}' > "$out/parametron-record-package/prm.record-package.json"
`
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake engine: %v", err)
		}
		executor := &EngineExecutor{EngineBin: scriptPath, Client: client}
		job := &PickedJob{
			ID:       101,
			JobToken: "job-token",
			Executor: "engine",
		}
		job.Workspace.Files = workspaceFiles
		completion := executor.RunJob(context.Background(), job, t.TempDir(), jobTimeout)
		if completion.Status != "passed" {
			t.Fatalf("engine completion = %+v (failure=%+v), want passed", completion, completion.Failure)
		}
	})

	t.Run("shell executor", func(t *testing.T) {
		executor := &ShellExecutor{Client: client}
		job := &PickedJob{
			ID:       102,
			JobToken: "job-token",
			Executor: "shell",
			JobDefinition: model.JobDefinition{
				Executor:  "shell",
				Script:    "cp input.txt out.txt",
				Artifacts: []string{"out.txt"},
			},
		}
		job.Workspace.Files = workspaceFiles
		completion := executor.RunJob(context.Background(), job, t.TempDir(), jobTimeout)
		if completion.Status != "passed" {
			t.Fatalf("shell completion = %+v (failure=%+v), want passed", completion, completion.Failure)
		}
	})

	t.Run("container executor", func(t *testing.T) {
		executor := &ContainerExecutor{
			Client: client,
			Runtime: staticContainerRuntime{run: func(ctx context.Context, request ContainerExecutionRequest, stdout, stderr io.Writer) (int, error) {
				if err := os.WriteFile(filepath.Join(request.WorkspaceDir, "out.txt"), []byte("container-artifact"), 0o644); err != nil {
					return 1, err
				}
				return 0, nil
			}},
		}
		job := &PickedJob{
			ID:       103,
			JobToken: "job-token",
			Executor: "container",
			JobDefinition: model.JobDefinition{
				Executor:  "container",
				Image:     "example/image:1",
				Command:   []string{"echo", "ok"},
				Artifacts: []string{"out.txt"},
			},
		}
		job.Workspace.Files = workspaceFiles
		completion := executor.RunJob(context.Background(), job, t.TempDir(), jobTimeout)
		if completion.Status != "passed" {
			t.Fatalf("container completion = %+v (failure=%+v), want passed", completion, completion.Failure)
		}
	})
}
