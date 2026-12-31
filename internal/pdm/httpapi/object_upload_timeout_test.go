package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/config"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func newObjectTimeoutTestServer(t *testing.T, readTimeout, uploadIdleTimeout time.Duration) (*httptest.Server, *objstore.Local, *objstore.Presigner) {
	t.Helper()
	dataDir := t.TempDir()
	db, err := storage.Open(filepath.Join(dataDir, "pdm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	st := store.New(db)
	user, err := st.EnsureBootstrapUser(context.Background(), config.BootstrapUsername, config.BootstrapEmail)
	if err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	objects := objstore.NewLocal(filepath.Join(dataDir, "objects"))
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	svc := service.New(st, filepath.Join(dataDir, "git"), objects, presigner)
	h, handler := newHandler(Config{
		DB:             db,
		Service:        svc,
		BootstrapToken: "test-token",
		RunnerToken:    "runner-token",
		BootstrapUser:  user,
	})
	h.objectUploadIdleTimeout = uploadIdleTimeout
	server := httptest.NewUnstartedServer(handler)
	server.Config.ReadTimeout = readTimeout
	server.Start()
	t.Cleanup(server.Close)
	return server, objects, presigner
}

func TestPutObjectExtendsReadDeadlineWhileDataArrives(t *testing.T) {
	server, objects, presigner := newObjectTimeoutTestServer(t, 120*time.Millisecond, 250*time.Millisecond)
	chunks := [][]byte{
		[]byte("chunk-1-"),
		[]byte("chunk-2-"),
		[]byte("chunk-3-"),
		[]byte("chunk-4-"),
		[]byte("chunk-5!"),
	}
	content := bytes.Join(chunks, nil)
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	putURL, _, err := presigner.PresignedPutURL(digest, int64(len(content)), time.Now().UTC())
	if err != nil {
		t.Fatalf("PresignedURL: %v", err)
	}

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		for i, chunk := range chunks {
			if i > 0 {
				time.Sleep(60 * time.Millisecond)
			}
			if _, writeErr := pw.Write(chunk); writeErr != nil {
				return
			}
		}
	}()
	req, err := http.NewRequest(http.MethodPut, server.URL+putURL, pr)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.ContentLength = int64(len(content))
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("slow upload failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("slow upload status = %d body=%s, want 200", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	stored, err := objects.Read(context.Background(), digest)
	if err != nil || !bytes.Equal(stored, content) {
		t.Fatalf("stored object mismatch err=%v len=%d", err, len(stored))
	}
}

func TestPutObjectStopsStalledUpload(t *testing.T) {
	server, objects, presigner := newObjectTimeoutTestServer(t, 120*time.Millisecond, 180*time.Millisecond)
	content := []byte("partial-then-stalled-upload")
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	putURL, _, err := presigner.PresignedPutURL(digest, int64(len(content)), time.Now().UTC())
	if err != nil {
		t.Fatalf("PresignedURL: %v", err)
	}

	pr, pw := io.Pipe()
	stopWriter := make(chan struct{})
	go func() {
		defer pw.Close()
		_, _ = pw.Write(content[:8])
		select {
		case <-stopWriter:
		case <-time.After(700 * time.Millisecond):
		}
	}()
	defer close(stopWriter)

	req, err := http.NewRequest(http.MethodPut, server.URL+putURL, pr)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.ContentLength = int64(len(content))
	started := time.Now()
	resp, err := server.Client().Do(req)
	elapsed := time.Since(started)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("stalled upload unexpectedly succeeded in %v", elapsed)
		}
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("stalled upload did not stop promptly: %v", elapsed)
	}
	if _, statErr := objects.Stat(context.Background(), digest); statErr == nil {
		t.Fatal("stalled upload should not store object")
	}
}

func TestPutObjectKeepsReadTimeoutForOtherRequests(t *testing.T) {
	server, _, presigner := newObjectTimeoutTestServer(t, 100*time.Millisecond, 2*time.Second)

	// Invalid signature must be rejected without extending the deadline.
	badDigest := strings.Repeat("a", 64)
	badURL, _, err := presigner.PresignedPutURL(badDigest, 1, time.Now().UTC().Add(-2*objstore.DefaultPresignTTL))
	if err != nil {
		t.Fatalf("PresignedURL: %v", err)
	}
	badResp, err := server.Client().Do(mustNewRequest(t, http.MethodPut, server.URL+badURL, strings.NewReader("x")))
	if err != nil {
		t.Fatalf("expired put request failed: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expired put status = %d, want 403", badResp.StatusCode)
	}

	// Non-object requests must still hit the server's ReadTimeout (100ms), not
	// the extended object upload idle timeout (2s).
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("POST /api/v1/auth/login HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"")); err != nil {
		t.Fatalf("write partial request: %v", err)
	}
	started := time.Now()
	_ = conn.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
	reply, readErr := io.ReadAll(conn)
	elapsed := time.Since(started)
	if readErr != nil {
		if netErr, ok := readErr.(net.Error); ok && netErr.Timeout() {
			t.Fatalf("non-object request waited for client read deadline (%v) instead of server ReadTimeout", elapsed)
		}
	}
	if elapsed > 700*time.Millisecond {
		t.Fatalf("non-object request took %v (reply=%q), expected server ReadTimeout near 100ms", elapsed, string(reply))
	}
}

func mustNewRequest(t *testing.T, method, url string, body io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	return req
}
