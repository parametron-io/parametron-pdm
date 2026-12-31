package runner

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"parametron/internal/pdm/model"
)

type lineRecorder struct {
	mu    sync.Mutex
	lines []string
}

func newRecordingMessageLog() (*messageLog, *lineRecorder) {
	rec := &lineRecorder{}
	ml := &messageLog{
		now:    time.Now,
		repeat: 10 * time.Minute,
		emit: func(msg string) {
			rec.mu.Lock()
			rec.lines = append(rec.lines, msg)
			rec.mu.Unlock()
		},
	}
	return ml, rec
}

func (r *lineRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}

func (r *lineRecorder) contains(substr string) bool {
	for _, line := range r.snapshot() {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

type scriptedRoundTripper struct {
	base http.RoundTripper

	mu      sync.Mutex
	dnsAll  bool
	dnsHost string
	refused bool
}

func (r *scriptedRoundTripper) setDNS(all bool, host string) {
	r.mu.Lock()
	r.dnsAll = all
	r.dnsHost = host
	r.refused = false
	r.mu.Unlock()
}

func (r *scriptedRoundTripper) setRefused() {
	r.mu.Lock()
	r.dnsAll = false
	r.dnsHost = ""
	r.refused = true
	r.mu.Unlock()
}

func (r *scriptedRoundTripper) clear() {
	r.mu.Lock()
	r.dnsAll = false
	r.dnsHost = ""
	r.refused = false
	r.mu.Unlock()
}

func (r *scriptedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	dnsAll, dnsHost, refused := r.dnsAll, r.dnsHost, r.refused
	r.mu.Unlock()
	host := req.URL.Hostname()
	if refused {
		return nil, syscall.ECONNREFUSED
	}
	if dnsAll || (dnsHost != "" && host == dnsHost) {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	base := r.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

func saveTestJoinState(t *testing.T, dataDir, serverURL string) RunnerState {
	t.Helper()
	state := RunnerState{
		Server:      serverURL,
		Token:       "pdp_runner_dnstest00000000000000000000000000000000000000000000000000",
		RunnerID:    41,
		JoinKeyHash: hashJoinKey("join-dns11-dns22-dns33-dns44"),
	}
	if err := newStateStore(dataDir).saveState(state); err != nil {
		t.Fatalf("save state: %v", err)
	}
	return state
}

func dnsTestConfig(serverURL, dataDir string) Config {
	return Config{
		PDMURL: serverURL, DataDir: dataDir, WorkDir: filepath.Join(dataDir, "work"),
		Name: "dns-runner", OS: "linux", EngineVersion: "dev",
		Adapters: []string{"freecad"}, Capabilities: []string{"engine"},
		LicenseSlots: 1, Scope: "global", EngineBin: "parametron",
		PollInterval: 10 * time.Millisecond, HeartbeatInterval: 20 * time.Millisecond,
		JobTimeout: time.Second, ExitOnNameNotFound: true, usesJoinMode: true,
	}
}

func TestNameNotFoundMessageClassification(t *testing.T) {
	nameErr := &net.DNSError{Err: "no such host", Name: "pdm.acme.example", IsNotFound: true}
	msg, refused := classifyJoinOrServerError("https://pdm.acme.example", nameErr)
	if refused || msg != "Cannot find pdm.acme.example: this computer does not know that name." {
		t.Fatalf("name-not-found classify = (%q, %v)", msg, refused)
	}
	msg, refused = classifyJoinOrServerError("https://pdm.acme.example", syscall.ECONNREFUSED)
	if refused || msg != formatNoConnection("https://pdm.acme.example") {
		t.Fatalf("refused classify = (%q, %v)", msg, refused)
	}
	timeoutErr := &net.DNSError{Err: "i/o timeout", Name: "pdm.acme.example", IsTimeout: true}
	msg, refused = classifyJoinOrServerError("https://pdm.acme.example", timeoutErr)
	if refused || msg != formatNoConnection("https://pdm.acme.example") {
		t.Fatalf("dns timeout classify = (%q, %v)", msg, refused)
	}
}

func TestNameNotFoundEndsRunnerAfterLimit(t *testing.T) {
	dataDir := t.TempDir()
	serverURL := "https://pdm.acme.example"
	original := saveTestJoinState(t, dataDir, serverURL)
	rt := &scriptedRoundTripper{}
	rt.setDNS(true, "pdm.acme.example")

	w := NewWorker(dnsTestConfig(serverURL, dataDir))
	w.Client.HTTP = &http.Client{Transport: rt}
	w.nameNotFoundExitAfter = 80 * time.Millisecond
	w.maxBackoff = 20 * time.Millisecond
	w.refusedRetry = 10 * time.Millisecond
	w.isRootFunc = func() bool { return false }
	ml, rec := newRecordingMessageLog()
	w.messages = ml

	started := time.Now()
	err := w.Run(context.Background())
	elapsed := time.Since(started)
	if err == nil || !strings.Contains(err.Error(), msgRestartingForDNS) {
		t.Fatalf("Run error = %v, want restart-for-DNS error", err)
	}
	if elapsed < 70*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("Run exited after %v, want about 80ms", elapsed)
	}
	wantName := formatNameNotFound("pdm.acme.example")
	if !rec.contains(wantName) || !rec.contains(msgRestartingForDNS) {
		t.Fatalf("messages missing name-not-found/restart lines: %q", rec.snapshot())
	}
	if rec.contains("Cannot reach") {
		t.Fatalf("name-not-found was reported as port/connection issue: %q", rec.snapshot())
	}
	got, err := newStateStore(dataDir).loadState()
	if err != nil || got == nil || *got != original {
		t.Fatalf("saved state changed after name-not-found exit: got=%+v err=%v want=%+v", got, err, original)
	}
}

func TestNameNotFoundBeforeJoinKeepsPendingToken(t *testing.T) {
	dataDir := t.TempDir()
	serverURL := "https://pdm.acme.example"
	joinKey := "join-dns11-dns22-dns33-dns44"
	rt := &scriptedRoundTripper{}
	rt.setDNS(true, "pdm.acme.example")
	cfg := dnsTestConfig(serverURL, dataDir)
	cfg.JoinKey = joinKey
	w := NewWorker(cfg)
	w.Client.HTTP = &http.Client{Transport: rt}
	w.nameNotFoundExitAfter = 50 * time.Millisecond
	w.maxBackoff = 15 * time.Millisecond
	w.refusedRetry = 10 * time.Millisecond
	w.isRootFunc = func() bool { return false }
	ml, _ := newRecordingMessageLog()
	w.messages = ml

	if err := w.Run(context.Background()); err == nil {
		t.Fatal("Run with unknown server name unexpectedly succeeded")
	}
	store := newStateStore(dataDir)
	pending, err := store.loadPending()
	if err != nil || pending == nil || pending.Token == "" || pending.JoinKeyHash != hashJoinKey(joinKey) {
		t.Fatalf("pending join token was not preserved: pending=%+v err=%v", pending, err)
	}
	if saved, err := store.loadState(); err != nil || saved != nil {
		t.Fatalf("state should not exist before first connection: saved=%+v err=%v", saved, err)
	}
}

func TestNameNotFoundFoundAgainBeforeLimitDoesNotExit(t *testing.T) {
	srv := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runner/register":
			_, _ = w.Write([]byte(`{"id":42,"name":"dns-runner","status":"online","storage_origin":null}`))
		case "/api/v1/runner/heartbeat":
			_, _ = w.Write([]byte(`{"check_requested":false}`))
		case "/api/v1/runner/tasks/pick":
			_, _ = w.Write([]byte(`{"job":null}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	dataDir := t.TempDir()
	saveTestJoinState(t, dataDir, srv.URL)
	rt := &scriptedRoundTripper{}
	rt.setDNS(true, "")
	w := NewWorker(dnsTestConfig(srv.URL, dataDir))
	w.Client.HTTP = &http.Client{Transport: rt}
	w.nameNotFoundExitAfter = 150 * time.Millisecond
	w.maxBackoff = 20 * time.Millisecond
	w.refusedRetry = 10 * time.Millisecond
	w.isRootFunc = func() bool { return false }
	w.checkFunc = func(context.Context, *string) selfCheckResult {
		return selfCheckResult{Check: &model.RunnerCheck{Status: model.RunnerCheckPassed}, CADVersion: "1.0.0"}
	}
	ml, rec := newRecordingMessageLog()
	w.messages = ml
	ready := make(chan struct{}, 1)
	w.onReady = func(int64, string) {
		select {
		case ready <- struct{}{}:
		default:
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	wantName := formatNameNotFound("127.0.0.1")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !rec.contains(wantName) {
		time.Sleep(5 * time.Millisecond)
	}
	if !rec.contains(wantName) {
		cancel()
		t.Fatalf("name-not-found message was not logged: %q", rec.snapshot())
	}
	rt.clear()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("runner exited before recovering: %v", err)
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("runner did not recover and become ready")
	}
	time.Sleep(220 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("runner exited despite name recovery before limit: %v", err)
	default:
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("canceled runner run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not stop after cancellation")
	}
	if rec.contains(msgRestartingForDNS) {
		t.Fatalf("unexpected restart message after recovery: %q", rec.snapshot())
	}
}

func TestRefusedConnectionNeverExitsOnNameNotFoundLimit(t *testing.T) {
	dataDir := t.TempDir()
	serverURL := "https://pdm.acme.example"
	saveTestJoinState(t, dataDir, serverURL)
	rt := &scriptedRoundTripper{}
	rt.setRefused()
	w := NewWorker(dnsTestConfig(serverURL, dataDir))
	w.Client.HTTP = &http.Client{Transport: rt}
	w.nameNotFoundExitAfter = 50 * time.Millisecond
	w.maxBackoff = 15 * time.Millisecond
	w.refusedRetry = 10 * time.Millisecond
	w.isRootFunc = func() bool { return false }
	ml, rec := newRecordingMessageLog()
	w.messages = ml

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !rec.contains("Cannot reach") {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(220 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("refused connection exited runner after name-not-found limit: %v", err)
	default:
	}
	if !rec.contains("Cannot reach") {
		cancel()
		t.Fatalf("refused connection did not log existing connection message: %q", rec.snapshot())
	}
	if rec.contains(msgRestartingForDNS) || rec.contains("Cannot find") {
		cancel()
		t.Fatalf("refused connection logged name-not-found behavior: %q", rec.snapshot())
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("canceled runner run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not stop after cancellation")
	}
}

func TestNameNotFoundWithoutFlagKeepsTrying(t *testing.T) {
	dataDir := t.TempDir()
	serverURL := "https://pdm.acme.example"
	saveTestJoinState(t, dataDir, serverURL)
	rt := &scriptedRoundTripper{}
	rt.setDNS(true, "pdm.acme.example")
	cfg := dnsTestConfig(serverURL, dataDir)
	cfg.ExitOnNameNotFound = false
	w := NewWorker(cfg)
	w.Client.HTTP = &http.Client{Transport: rt}
	w.nameNotFoundExitAfter = 40 * time.Millisecond
	w.maxBackoff = 15 * time.Millisecond
	w.refusedRetry = 10 * time.Millisecond
	w.isRootFunc = func() bool { return false }
	ml, rec := newRecordingMessageLog()
	w.messages = ml

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !rec.contains(formatNameNotFound("pdm.acme.example")) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(220 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("runner exited without --exit-on-name-not-found: %v", err)
	default:
	}
	if !rec.contains(formatNameNotFound("pdm.acme.example")) {
		cancel()
		t.Fatalf("missing name-not-found message: %q", rec.snapshot())
	}
	if rec.contains(msgRestartingForDNS) {
		cancel()
		t.Fatalf("restart message emitted without flag: %q", rec.snapshot())
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("canceled runner run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not stop after cancellation")
	}
}

func TestNameNotFoundForStorageEndsRunnerAfterLimit(t *testing.T) {
	srv := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runner/register":
			_, _ = w.Write([]byte(`{"id":43,"name":"dns-storage-runner","status":"online","storage_origin":"http://s3.acme.example:9000"}`))
		case "/api/v1/runner/heartbeat":
			_, _ = w.Write([]byte(`{"check_requested":false}`))
		case "/api/v1/runner/tasks/pick":
			_, _ = w.Write([]byte(`{"job":null}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	dataDir := t.TempDir()
	saveTestJoinState(t, dataDir, srv.URL)
	rt := &scriptedRoundTripper{}
	rt.setDNS(false, "s3.acme.example")
	w := NewWorker(dnsTestConfig(srv.URL, dataDir))
	w.Client.HTTP = &http.Client{Transport: rt}
	w.nameNotFoundExitAfter = 80 * time.Millisecond
	w.maxBackoff = 20 * time.Millisecond
	w.refusedRetry = 10 * time.Millisecond
	w.isRootFunc = func() bool { return false }
	w.freeCADBin = writeFakeFreeCADScript(t, `echo '{"freecadVersion":"1.1.4","status":"ok"}'`)
	ml, rec := newRecordingMessageLog()
	w.messages = ml

	started := time.Now()
	err := w.Run(context.Background())
	elapsed := time.Since(started)
	if err == nil || !strings.Contains(err.Error(), msgRestartingForDNS) {
		t.Fatalf("Run error = %v, want restart-for-DNS error", err)
	}
	if elapsed < 70*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("Run exited after %v, want about 80ms", elapsed)
	}
	want := formatNameNotFound("s3.acme.example")
	if !rec.contains(want) || !rec.contains(msgRestartingForDNS) {
		t.Fatalf("storage name-not-found messages missing: %q", rec.snapshot())
	}
	if rec.contains("Cannot reach s3.acme.example") {
		t.Fatalf("storage name-not-found used old port message: %q", rec.snapshot())
	}
}

func TestNameNotFoundWatcherTracksHostsIndependently(t *testing.T) {
	// A successful request to another host must not clear a failing storage name.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	rt := &scriptedRoundTripper{}
	rt.setDNS(false, "s3.acme.example")
	client := &http.Client{Transport: rt}
	watcher := newNameNotFoundWatcher(true, 40*time.Millisecond, nil)
	expired := make(chan string, 1)
	watcher.onExpire = func(host string) { expired <- host }
	rtWatcher := &nameNotFoundObservingTransport{base: rt, watcher: watcher}
	client.Transport = rtWatcher

	if _, err := client.Get("http://s3.acme.example:9000/"); err == nil {
		t.Fatal("expected DNS error for storage host")
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("other host request failed: %v", err)
	}
	_ = resp.Body.Close()
	select {
	case host := <-expired:
		if host != "s3.acme.example" {
			t.Fatalf("expired host = %q, want s3.acme.example", host)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("storage name failure did not expire despite other host success")
	}
	watcher.Stop()
}
