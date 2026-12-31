package runner

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"parametron/internal/pdm/model"
)

func newFakeJoinServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

func writeFakeFreeCADScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "parametron-freecad")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write fake parametron-freecad: %v", err)
	}
	return path
}

func testMessageLog(now func() time.Time) (*messageLog, *[]string) {
	var mu sync.Mutex
	var lines []string
	ml := &messageLog{
		now:    now,
		repeat: 10 * time.Minute,
		emit: func(msg string) {
			mu.Lock()
			lines = append(lines, msg)
			mu.Unlock()
		},
	}
	return ml, &lines
}

func TestMessagesExactTextDedupeAndRepeat(t *testing.T) {
	cur := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
	ml, lines := testMessageLog(func() time.Time { return cur })

	ml.Say(formatNoConnection("https://pdm.acme.example"))
	ml.Say(formatNoConnection("https://pdm.acme.example")) // duplicate within 10m -> suppressed
	cur = cur.Add(9 * time.Minute)
	ml.Say(formatNoConnection("https://pdm.acme.example")) // still within 10m -> suppressed
	cur = cur.Add(2 * time.Minute)
	ml.Say(formatNoConnection("https://pdm.acme.example")) // >= 10m -> emitted again
	ml.Say(formatUntrustedCert("https://pdm.acme.example"))
	ml.Say(msgKeyInvalidOrUsed)
	ml.Say(msgKeyExpired)
	ml.Say(msgTokenRefused)
	ml.Say(formatStorageUnreachable("https://s3.acme.example:9000"))
	ml.Say(formatReady("https://pdm.acme.example", "office-1"))

	want := []string{
		"Cannot reach pdm.acme.example: this computer must be able to open port 443 on the server.",
		"Cannot reach pdm.acme.example: this computer must be able to open port 443 on the server.",
		"The certificate of pdm.acme.example is not trusted.",
		"Key was already used or is not valid. Create a new command in Studio.",
		"Key has expired. Create a new command in Studio.",
		"This runner was removed or got a new command in Studio.",
		"Cannot reach s3.acme.example: this computer must also reach the file storage on port 9000.",
		"Connected to pdm.acme.example as office-1. Ready for work.",
	}
	if len(*lines) != len(want) {
		t.Fatalf("got %d lines %q, want %d %q", len(*lines), *lines, len(want), want)
	}
	for i := range want {
		if (*lines)[i] != want[i] {
			t.Fatalf("line[%d] = %q, want %q", i, (*lines)[i], want[i])
		}
	}

	// Verify certificate error classification produces exact cert message.
	certErr := &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}
	if msg, refused := classifyJoinOrServerError("https://pdm.acme.example", certErr); refused || msg != "The certificate of pdm.acme.example is not trusted." {
		t.Fatalf("cert classify = (%q, %v)", msg, refused)
	}
	// Verify join key API errors.
	for _, code := range []string{"join_key_used", "invalid_join_key"} {
		msg, refused := classifyJoinOrServerError("https://pdm.acme.example", &APIError{Status: 409, Code: code})
		if !refused || msg != msgKeyInvalidOrUsed {
			t.Fatalf("%s classify = (%q, %v)", code, msg, refused)
		}
	}
	if msg, refused := classifyJoinOrServerError("https://pdm.acme.example", &APIError{Status: 410, Code: "join_key_expired"}); !refused || msg != msgKeyExpired {
		t.Fatalf("expired classify = (%q, %v)", msg, refused)
	}
	if msg, refused := classifyJoinOrServerError("https://pdm.acme.example", &APIError{Status: 401, Code: "invalid_runner_token"}); !refused || msg != msgTokenRefused {
		t.Fatalf("401 classify = (%q, %v)", msg, refused)
	}
	if msg, refused := classifyJoinOrServerError("https://pdm.acme.example", &APIError{Status: 403, Code: "runner_revoked"}); !refused || msg != msgTokenRefused {
		t.Fatalf("revoked classify = (%q, %v)", msg, refused)
	}
	// Verify growing backoff capped at 1m.
	var b time.Duration
	for i := 0; i < 10; i++ {
		b = nextBackoff(b, time.Minute)
	}
	if b != time.Minute {
		t.Fatalf("capped backoff = %v, want 1m", b)
	}
}

func TestJoinFirstStartRestartNoKeyAndNewServer(t *testing.T) {
	dataDir := t.TempDir()
	workDir := t.TempDir()

	// No key and no saved data -> exact message.
	w := NewWorker(Config{
		DataDir: dataDir, WorkDir: workDir, Name: "r1", OS: "linux", EngineVersion: "dev",
		Adapters: []string{"freecad"}, Capabilities: []string{"engine"}, LicenseSlots: 1,
		PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond, JobTimeout: time.Second,
		Once: true, usesJoinMode: true,
	})
	err := w.Run(context.Background())
	if err == nil || err.Error() != msgNoJoinKey {
		t.Fatalf("no key error = %v, want %q", err, msgNoJoinKey)
	}

	var joinCalls, regCalls atomic.Int32
	var mu sync.Mutex
	var joinedToken string
	var regCADVersion string
	var regName, regScope string
	srv := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runner/join":
			joinCalls.Add(1)
			var body struct {
				JoinKey string `json:"join_key"`
				Token   string `json:"token"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			joinedToken = body.Token
			mu.Unlock()
			_, _ = w.Write([]byte(`{"runner_id":42,"name":"office-1","scope":"global"}`))
		case "/api/v1/runner/register":
			regCalls.Add(1)
			var body RegistrationRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			regName = body.Name
			regScope = body.Scope
			if body.CADVersion != "" {
				regCADVersion = body.CADVersion
			}
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":42,"name":"office-1","status":"online","storage_origin":null}`))
		case "/api/v1/runner/tasks/pick":
			_, _ = w.Write([]byte(`{"job":null}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	freecadOK := writeFakeFreeCADScript(t, `echo '{"freecadVersion":["1","0","2","fake"],"host":"freecadcmd","status":"ok"}'`)
	key1 := "join-abcde-fghjk-mnpqr-stuvw"
	ml, lines := testMessageLog(time.Now)
	w = NewWorker(Config{
		PDMURL: srv.URL, JoinKey: key1, DataDir: dataDir, WorkDir: workDir, Name: "r1",
		OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"}, Capabilities: []string{"engine"},
		LicenseSlots: 1, PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond,
		JobTimeout: time.Second, Once: true, usesJoinMode: true,
	})
	w.freeCADBin = freecadOK
	w.messages = ml
	if err := w.Run(context.Background()); err != nil {
		t.Fatalf("first start: %v", err)
	}
	if joinCalls.Load() != 1 || regName != "" || regScope != "" || regCADVersion != "1.0.2" {
		t.Fatalf("joinCalls=%d regName=%q regScope=%q cadVersion=%q", joinCalls.Load(), regName, regScope, regCADVersion)
	}
	// Verify state.json mode 0600, dir mode 0700, contents, and no secret in logs.
	dirInfo, err := os.Stat(dataDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dataDir mode = %v err=%v, want 0700", dirInfo.Mode().Perm(), err)
	}
	statePath := filepath.Join(dataDir, runnerStateFileName)
	fileInfo, err := os.Stat(statePath)
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("state.json mode = %v err=%v, want 0600", fileInfo.Mode().Perm(), err)
	}
	st, err := newStateStore(dataDir).loadState()
	if err != nil || st == nil || st.RunnerID != 42 || st.Server != srv.URL || st.JoinKeyHash != hashJoinKey(key1) || st.Token != joinedToken {
		t.Fatalf("saved state = %+v err=%v", st, err)
	}
	for _, line := range *lines {
		if strings.Contains(line, key1) || strings.Contains(line, joinedToken) {
			t.Fatalf("log leaked secret: %q", line)
		}
	}

	// Restart with the same join key -> must reuse saved state (no second join).
	w2 := NewWorker(Config{
		PDMURL: srv.URL, JoinKey: key1, DataDir: dataDir, WorkDir: workDir, Name: "r1",
		OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"}, Capabilities: []string{"engine"},
		LicenseSlots: 1, PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond,
		JobTimeout: time.Second, Once: true, usesJoinMode: true,
	})
	w2.freeCADBin = freecadOK
	if err := w2.Run(context.Background()); err != nil {
		t.Fatalf("restart with same key: %v", err)
	}
	if joinCalls.Load() != 1 {
		t.Fatalf("expected no second join on restart, joinCalls=%d", joinCalls.Load())
	}

	// Restart with no key and a new PARAMETRON_SERVER -> uses new address and saves only after it worked.
	srv2 := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runner/register":
			_, _ = w.Write([]byte(`{"id":42,"name":"office-1","status":"online","storage_origin":null}`))
		case "/api/v1/runner/tasks/pick":
			_, _ = w.Write([]byte(`{"job":null}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	w3 := NewWorker(Config{
		PDMURL: srv2.URL, DataDir: dataDir, WorkDir: workDir, Name: "r1",
		OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"}, Capabilities: []string{"engine"},
		LicenseSlots: 1, PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond,
		JobTimeout: time.Second, Once: true, usesJoinMode: true,
	})
	w3.freeCADBin = freecadOK
	if err := w3.Run(context.Background()); err != nil {
		t.Fatalf("restart with new server: %v", err)
	}
	st, err = newStateStore(dataDir).loadState()
	if err != nil || st.Server != srv2.URL {
		t.Fatalf("new server not saved: %+v err=%v", st, err)
	}
}

func TestJoinNewKeyOverOldDataLostAnswerAndFullDisk(t *testing.T) {
	dataDir := t.TempDir()
	workDir := t.TempDir()
	ss := newStateStore(dataDir)
	oldState := RunnerState{
		Server: "http://old.example", Token: "pdp_runner_oldtoken000000000000000000000000000000000000000000000000",
		RunnerID: 7, JoinKeyHash: hashJoinKey("join-11111-11111-11111-11111"),
	}
	if err := ss.saveState(oldState); err != nil {
		t.Fatalf("seed old state: %v", err)
	}

	// 1. Full disk while saving pending token -> join is not called, old state intact.
	var joinCalls atomic.Int32
	srv := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		joinCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	ssFull := newStateStore(dataDir)
	ssFull.writeAtomic = func(path string, data []byte, perm os.FileMode) error {
		return syscall.ENOSPC
	}
	wFull := NewWorker(Config{
		PDMURL: srv.URL, JoinKey: "join-22222-22222-22222-22222", DataDir: dataDir, WorkDir: workDir,
		Name: "r1", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"}, Capabilities: []string{"engine"},
		LicenseSlots: 1, PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond,
		JobTimeout: time.Second, Once: true, usesJoinMode: true,
	})
	wFull.stateStore = ssFull
	if err := wFull.Run(context.Background()); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("full disk error = %v, want ENOSPC", err)
	}
	if joinCalls.Load() != 0 {
		t.Fatalf("join called despite full disk: %d", joinCalls.Load())
	}
	got, _ := ss.loadState()
	if got == nil || *got != oldState {
		t.Fatalf("old state altered on full disk: %+v", got)
	}

	// 2. New key over old data where join is refused -> old state stays untouched.
	refuseSrv := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"join_key_used","message":"already used"}}`))
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ml, lines := testMessageLog(time.Now)
	baseEmit := ml.emit
	ml.emit = func(msg string) {
		baseEmit(msg)
		if msg == msgKeyInvalidOrUsed {
			cancel()
		}
	}
	wRefuse := NewWorker(Config{
		PDMURL: refuseSrv.URL, JoinKey: "join-33333-33333-33333-33333", DataDir: dataDir, WorkDir: workDir,
		Name: "r1", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"}, Capabilities: []string{"engine"},
		LicenseSlots: 1, PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond,
		JobTimeout: time.Second, usesJoinMode: true,
	})
	wRefuse.refusedRetry = time.Second
	wRefuse.messages = ml
	_ = wRefuse.Run(ctx)
	got, _ = ss.loadState()
	if got == nil || *got != oldState {
		t.Fatalf("old state altered on refused new key: %+v", got)
	}
	if len(*lines) == 0 || !strings.Contains(strings.Join(*lines, "\n"), msgKeyInvalidOrUsed) {
		t.Fatalf("missing key refused message: %q", *lines)
	}

	// 3. Lost answer while joining -> first attempt saves token, server claims key, client loses response;
	//    second attempt reuses the exact same token idempotently and replaces old state.
	var mu sync.Mutex
	var tokens []string
	var attempt int
	lostSrv := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runner/join":
			var body struct {
				Token string `json:"token"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			tokens = append(tokens, body.Token)
			attempt++
			n := attempt
			mu.Unlock()
			if n == 1 {
				// Simulate dropped connection after server accepted join.
				hj, ok := w.(http.Hijacker)
				if ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(`{"runner_id":99,"name":"replaced","scope":"global"}`))
		case "/api/v1/runner/register":
			_, _ = w.Write([]byte(`{"id":99,"name":"replaced","status":"online","storage_origin":null}`))
		case "/api/v1/runner/tasks/pick":
			_, _ = w.Write([]byte(`{"job":null}`))
		}
	})
	freecadOK := writeFakeFreeCADScript(t, `echo '{"freecadVersion":"1.0.0","status":"ok"}'`)
	wLost := NewWorker(Config{
		PDMURL: lostSrv.URL, JoinKey: "join-44444-44444-44444-44444", DataDir: dataDir, WorkDir: workDir,
		Name: "r1", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"}, Capabilities: []string{"engine"},
		LicenseSlots: 1, PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond,
		JobTimeout: time.Second, Once: true, usesJoinMode: true,
	})
	wLost.freeCADBin = freecadOK
	wLost.maxBackoff = 15 * time.Millisecond
	if err := wLost.Run(context.Background()); err != nil {
		t.Fatalf("lost answer retry failed: %v", err)
	}
	if len(tokens) < 2 || tokens[0] == "" || tokens[0] != tokens[1] {
		t.Fatalf("lost answer did not reuse saved token: %v", tokens)
	}
	got, _ = ss.loadState()
	if got == nil || got.RunnerID != 99 || got.Token != tokens[0] || got.JoinKeyHash != hashJoinKey("join-44444-44444-44444-44444") {
		t.Fatalf("state after lost answer retry = %+v", got)
	}
	if _, err := os.Stat(ss.pendingPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending-join.json should be removed after successful save, err=%v", err)
	}

	// 4. Full disk while saving state.json after join succeeds -> old state intact and pending-join.json kept.
	preSaveState := *got
	var saveCount int
	ssSaveFail := newStateStore(dataDir)
	ssSaveFail.writeAtomic = func(path string, data []byte, perm os.FileMode) error {
		saveCount++
		if saveCount == 1 {
			return writeFileAtomic(path, data, perm) // pending-join.json succeeds
		}
		return syscall.ENOSPC // state.json fails
	}
	okSrv := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"runner_id":100,"name":"r100","scope":"global"}`))
	})
	wSaveFail := NewWorker(Config{
		PDMURL: okSrv.URL, JoinKey: "join-66666-66666-66666-66666", DataDir: dataDir, WorkDir: workDir,
		Name: "r1", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"}, Capabilities: []string{"engine"},
		LicenseSlots: 1, PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond,
		JobTimeout: time.Second, Once: true, usesJoinMode: true,
	})
	wSaveFail.stateStore = ssSaveFail
	if err := wSaveFail.Run(context.Background()); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("saveState full disk error = %v, want ENOSPC", err)
	}
	got, _ = ss.loadState()
	if got == nil || *got != preSaveState {
		t.Fatalf("old state altered when saveState failed: %+v", got)
	}
	if p, _ := ss.loadPending(); p == nil || p.JoinKeyHash != hashJoinKey("join-66666-66666-66666-66666") {
		t.Fatalf("pending-join.json not preserved after saveState failure: %+v", p)
	}
}

func TestSelfCheckStorageFailureFreeCADFailureRecoveryAndCheckRequested(t *testing.T) {
	// 1. Storage check: any HTTP status counts as reached; unreachable fails with exact message.
	storageSrv := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	origin := storageSrv.URL
	freecadOK := writeFakeFreeCADScript(t, `echo '{"freecadVersion":["1","1","0"],"status":"ok"}'`)
	res := runSelfCheck(context.Background(), storageSrv.Client(), &origin, freecadOK, 5*time.Second, nil)
	if res.Check.Status != model.RunnerCheckPassed || res.CADVersion != "1.1.0" {
		t.Fatalf("storage 403 + freecad ok = %+v", res)
	}
	storageSrv.Close()
	res = runSelfCheck(context.Background(), &http.Client{}, &origin, freecadOK, 5*time.Second, nil)
	if res.Check.Status != model.RunnerCheckFailed || res.Check.Code != model.RunnerCheckCodeStorageUnreachable ||
		!strings.Contains(res.LogMessage, "this computer must also reach the file storage on port") {
		t.Fatalf("unreachable storage = %+v", res)
	}

	// 2. FreeCAD check failure (bad status / non-zero exit / timeout).
	freecadBad := writeFakeFreeCADScript(t, `echo '{"status":"error"}'`)
	res = runSelfCheck(context.Background(), nil, nil, freecadBad, 5*time.Second, nil)
	if res.Check.Status != model.RunnerCheckFailed || res.Check.Code != model.RunnerCheckCodeFreeCADFailed {
		t.Fatalf("freecad bad status = %+v", res)
	}
	freecadSlow := writeFakeFreeCADScript(t, `sleep 5`)
	res = runSelfCheck(context.Background(), nil, nil, freecadSlow, 80*time.Millisecond, nil)
	if res.Check.Status != model.RunnerCheckFailed || res.Check.Code != model.RunnerCheckCodeFreeCADFailed || !strings.Contains(res.Check.Detail, "timed out") {
		t.Fatalf("freecad timeout = %+v", res)
	}

	// 3. Worker failed check -> takes no job, heartbeats fast, retries check, recovers without restart,
	//    and handles check_requested from heartbeat.
	var mu sync.Mutex
	var checkPhase atomic.Int32 // 0=fail, 1=pass, 2=pass(after check_requested)
	var pickCount atomic.Int32
	var hbCount atomic.Int32
	var sentCheckRequested atomic.Bool
	var lastCheckStatus string
	var checkCalls atomic.Int32
	recoveredCh := make(chan struct{}, 2)

	srv := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runner/register":
			var body RegistrationRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Check != nil {
				mu.Lock()
				lastCheckStatus = body.Check.Status
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{"id":10,"name":"chk-runner","status":"online","storage_origin":null}`))
		case "/api/v1/runner/heartbeat":
			hbCount.Add(1)
			var body struct {
				Check *model.RunnerCheck `json:"check"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Check != nil {
				mu.Lock()
				lastCheckStatus = body.Check.Status
				mu.Unlock()
			}
			requestCheck := false
			if pickCount.Load() >= 1 && !sentCheckRequested.Swap(true) {
				requestCheck = true
			}
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{CheckRequested: requestCheck})
		case "/api/v1/runner/tasks/pick":
			pickCount.Add(1)
			_, _ = w.Write([]byte(`{"job":null}`))
		}
	})
	dataDir := t.TempDir()
	_ = newStateStore(dataDir).saveState(RunnerState{
		Server: srv.URL, Token: "pdp_runner_validtoken00000000000000000000000000000000000000000000000",
		RunnerID: 10, JoinKeyHash: hashJoinKey("join-55555-55555-55555-55555"),
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := NewWorker(Config{
		DataDir: dataDir, WorkDir: t.TempDir(), Name: "chk-runner", OS: "linux", EngineVersion: "dev",
		Adapters: []string{"freecad"}, Capabilities: []string{"engine"}, LicenseSlots: 1,
		PollInterval: 20 * time.Millisecond, HeartbeatInterval: 25 * time.Millisecond, JobTimeout: time.Second,
		usesJoinMode: true,
	})
	w.failedHBInterval = 15 * time.Millisecond
	w.failedCheckRetry = 50 * time.Millisecond
	w.checkFunc = func(ctx context.Context, storageOrigin *string) selfCheckResult {
		n := checkCalls.Add(1)
		if n == 1 {
			return selfCheckResult{
				Check:      &model.RunnerCheck{Status: model.RunnerCheckFailed, Code: model.RunnerCheckCodeFreeCADFailed, Detail: "broken"},
				LogMessage: "broken",
			}
		}
		checkPhase.Store(n)
		return selfCheckResult{
			Check:      &model.RunnerCheck{Status: model.RunnerCheckPassed},
			CADVersion: "1.1.0",
		}
	}
	w.onReady = func(runnerID int64, name string) {
		select {
		case recoveredCh <- struct{}{}:
		default:
		}
	}
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	// Wait for recovery after failed initial check.
	select {
	case <-recoveredCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("runner did not recover from failed check; calls=%d picks=%d hb=%d", checkCalls.Load(), pickCount.Load(), hbCount.Load())
	}
	// Wait for check_requested to trigger another check (>= 3 total calls).
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && checkCalls.Load() < 3 {
		time.Sleep(15 * time.Millisecond)
	}
	cancel()
	<-done
	if checkCalls.Load() < 3 {
		t.Fatalf("expected check_requested to trigger 3rd check, got %d", checkCalls.Load())
	}
	if pickCount.Load() == 0 {
		t.Fatalf("expected picks after recovery")
	}
	if hbCount.Load() < 2 {
		t.Fatalf("expected heartbeats during failed check, got %d", hbCount.Load())
	}
	mu.Lock()
	gotStatus := lastCheckStatus
	mu.Unlock()
	if gotStatus != model.RunnerCheckPassed {
		t.Fatalf("last check status = %q, want passed", gotStatus)
	}
}

func TestEngineAndShellJobsCannotReadTokenFromEnvOrProc(t *testing.T) {
	runnerToken := "pdp_runner_secret0000111122223333444455556666777788889999aaaabbbb"
	joinKey := "join-secre-tkey1-23456-789ab"
	t.Setenv("PARAMETRON_RUNNER_TOKEN", runnerToken)
	t.Setenv("PARAMETRON_JOIN_KEY", joinKey)
	t.Setenv("PDM_BOOTSTRAP_TOKEN", "bootstrap-secret-xyz")

	dataDir := t.TempDir()
	workDir := t.TempDir()
	if err := newStateStore(dataDir).saveState(RunnerState{
		Server: "http://127.0.0.1:1", Token: runnerToken, RunnerID: 1, JoinKeyHash: hashJoinKey(joinKey),
	}); err != nil {
		t.Fatalf("save state: %v", err)
	}

	probeScript := fmt.Sprintf(`
set -u
echo "ENV_TOKEN=${PARAMETRON_RUNNER_TOKEN:-}"
echo "ENV_JOIN=${PARAMETRON_JOIN_KEY:-}"
echo "ENV_BOOT=${PDM_BOOTSTRAP_TOKEN:-}"
if [ -r /proc/%d/environ ] && tr '\0' '\n' < /proc/%d/environ | grep -Fq '%s'; then
  echo "PROC_LEAK=yes"
else
  echo "PROC_LEAK=no"
fi
`, os.Getpid(), os.Getpid(), runnerToken)

	// 1. Shell job.
	shellExec := &ShellExecutor{Client: &Client{Token: runnerToken}}
	shellJob := &PickedJob{
		ID: 101, Executor: "shell",
		JobDefinition: model.JobDefinition{Executor: "shell", Script: probeScript},
	}
	res := shellExec.RunJob(context.Background(), shellJob, workDir, 5*time.Second)
	if res.Status != "failed" {
		// Shell job succeeds and we inspect output via artifact.
	}
	shellArtifactJob := &PickedJob{
		ID: 102, Executor: "shell",
		JobDefinition: model.JobDefinition{
			Executor:  "shell",
			Script:    probeScript + "\n > /dev/null\n",
			Artifacts: []string{},
		},
	}
	// Run with exit 1 so log_tail captures stdout directly without needing an upload server.
	shellArtifactJob.JobDefinition.Script = probeScript + "\nexit 1\n"
	res = shellExec.RunJob(context.Background(), shellArtifactJob, workDir, 5*time.Second)
	if res.Failure == nil || !strings.Contains(res.Failure.LogTail, "ENV_TOKEN=\n") ||
		!strings.Contains(res.Failure.LogTail, "ENV_JOIN=\n") ||
		!strings.Contains(res.Failure.LogTail, "ENV_BOOT=\n") ||
		!strings.Contains(res.Failure.LogTail, "PROC_LEAK=no") {
		t.Fatalf("shell token probe failed: %+v", res)
	}

	// 2. Engine job.
	fakeEngine := filepath.Join(t.TempDir(), "fake-engine")
	if err := os.WriteFile(fakeEngine, []byte("#!/bin/sh\n"+probeScript+"\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write fake engine: %v", err)
	}
	engExec := &EngineExecutor{EngineBin: fakeEngine, Client: &Client{Token: runnerToken}}
	engJob := &PickedJob{ID: 103, Executor: "engine"}
	engRes := engExec.RunJob(context.Background(), engJob, workDir, 5*time.Second)
	if engRes.Failure == nil || !strings.Contains(engRes.Failure.LogTail, "ENV_TOKEN=\n") ||
		!strings.Contains(engRes.Failure.LogTail, "ENV_JOIN=\n") ||
		!strings.Contains(engRes.Failure.LogTail, "ENV_BOOT=\n") ||
		!strings.Contains(engRes.Failure.LogTail, "PROC_LEAK=no") {
		t.Fatalf("engine token probe failed: %+v", engRes)
	}

	// 3. Data dir and state.json permissions must deny group/other reads.
	dirInfo, err := os.Stat(dataDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dataDir perm = %v err=%v, want 0700", dirInfo.Mode().Perm(), err)
	}
	fileInfo, err := os.Stat(filepath.Join(dataDir, runnerStateFileName))
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("state.json perm = %v err=%v, want 0600", fileInfo.Mode().Perm(), err)
	}
}

func TestJobCannotReadDataDirOrRunnerProcAsJobUser(t *testing.T) {
	if !isRoot() {
		t.Skip("requires root to drop job privileges to --job-user")
	}
	userName := strings.TrimSpace(os.Getenv("PARAMETRON_TEST_JOB_USER"))
	if userName == "" {
		userName = "nobody"
	}
	ju, err := resolveJobUser(userName)
	if err != nil {
		t.Fatalf("resolveJobUser(%s): %v", userName, err)
	}
	runnerToken := "pdp_runner_rootsec0000111122223333444455556666777788889999aaaabbbb"
	dataDir := t.TempDir()
	workDir := t.TempDir()
	if err := os.Chmod(workDir, 0o755); err != nil {
		t.Fatalf("chmod workDir: %v", err)
	}
	if err := newStateStore(dataDir).saveState(RunnerState{
		Server: "http://127.0.0.1:1", Token: runnerToken, RunnerID: 1, JoinKeyHash: hashJoinKey("k"),
	}); err != nil {
		t.Fatalf("saveState: %v", err)
	}
	probe := fmt.Sprintf(`
if cat %q 2>/dev/null; then echo "DATA_LEAK=yes"; else echo "DATA_LEAK=no"; fi
if cat /proc/%d/environ 2>/dev/null; then echo "PROC_LEAK=yes"; else echo "PROC_LEAK=no"; fi
exit 1
`, filepath.Join(dataDir, runnerStateFileName), os.Getpid())

	shellRes := (&ShellExecutor{Client: &Client{Token: runnerToken}, JobUser: ju}).RunJob(
		context.Background(),
		&PickedJob{ID: 201, Executor: "shell", JobDefinition: model.JobDefinition{Executor: "shell", Script: probe}},
		workDir, 5*time.Second,
	)
	if shellRes.Failure == nil || !strings.Contains(shellRes.Failure.LogTail, "DATA_LEAK=no") || !strings.Contains(shellRes.Failure.LogTail, "PROC_LEAK=no") {
		t.Fatalf("shell root isolation failed: %+v", shellRes)
	}
	fakeEngine := filepath.Join(t.TempDir(), "fake-engine")
	if err := os.WriteFile(fakeEngine, []byte("#!/bin/sh\n"+probe+"\n"), 0o755); err != nil {
		t.Fatalf("write fake engine: %v", err)
	}
	engRes := (&EngineExecutor{EngineBin: fakeEngine, Client: &Client{Token: runnerToken}, JobUser: ju}).RunJob(
		context.Background(), &PickedJob{ID: 202, Executor: "engine"}, workDir, 5*time.Second,
	)
	if engRes.Failure == nil || !strings.Contains(engRes.Failure.LogTail, "DATA_LEAK=no") || !strings.Contains(engRes.Failure.LogTail, "PROC_LEAK=no") {
		t.Fatalf("engine root isolation failed: %+v", engRes)
	}
}

func TestJobUserHelpers(t *testing.T) {
	if _, err := resolveJobUser("root"); err == nil {
		t.Fatalf("expected resolveJobUser(root) to fail")
	}
	u, err := resolveJobUser("nobody")
	if err != nil || u.UID == 0 {
		t.Fatalf("resolveJobUser(nobody) = %+v err=%v", u, err)
	}
}

func TestRunnerHasNoListeningSocket(t *testing.T) {
	readyCh := make(chan struct{}, 1)
	srv := newFakeJoinServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runner/join":
			_, _ = w.Write([]byte(`{"runner_id":7,"name":"listen-check","scope":"global"}`))
		case "/api/v1/runner/register":
			_, _ = w.Write([]byte(`{"id":7,"name":"listen-check","status":"online","storage_origin":null}`))
		case "/api/v1/runner/heartbeat":
			select {
			case readyCh <- struct{}{}:
			default:
			}
			_, _ = w.Write([]byte(`{"check_requested":false}`))
		case "/api/v1/runner/tasks/pick":
			select {
			case readyCh <- struct{}{}:
			default:
			}
			_, _ = w.Write([]byte(`{"job":null}`))
		}
	})

	binDir := t.TempDir()
	runnerBin := filepath.Join(binDir, "parametron-runner")
	build := exec.Command("go", "build", "-o", runnerBin, "../../../cmd/parametron-runner")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build parametron-runner: %v\n%s", err, string(out))
	}
	fakeFC := filepath.Join(binDir, "parametron-freecad")
	if err := os.WriteFile(fakeFC, []byte("#!/bin/sh\necho '{\"freecadVersion\":\"1.0.0\",\"status\":\"ok\"}'\n"), 0o755); err != nil {
		t.Fatalf("write fake parametron-freecad: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, runnerBin, "--heartbeat-interval", "100ms", "--poll-interval", "100ms", "--work-dir", t.TempDir())
	cmd.Env = []string{
		"PATH=" + binDir + ":" + os.Getenv("PATH"),
		"PARAMETRON_SERVER=" + srv.URL,
		"PARAMETRON_JOIN_KEY=join-listn-check-12345-67890",
		"PARAMETRON_RUNNER_DATA=" + t.TempDir(),
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start runner: %v", err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()

	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("runner did not connect in time")
	}

	if hasListen, detail := processHasListeningTCPSocket(cmd.Process.Pid); hasListen {
		t.Fatalf("runner opened a listening TCP socket: %s", detail)
	}
}

func processHasListeningTCPSocket(pid int) (bool, string) {
	fdDir := fmt.Sprintf("/proc/%d/fd", pid)
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return false, ""
	}
	inodes := map[string]struct{}{}
	for _, entry := range entries {
		link, err := os.Readlink(filepath.Join(fdDir, entry.Name()))
		if err != nil || !strings.HasPrefix(link, "socket:[") || !strings.HasSuffix(link, "]") {
			continue
		}
		inodes[link[len("socket:["):len(link)-1]] = struct{}{}
	}
	if len(inodes) == 0 {
		return false, ""
	}
	for _, table := range []string{fmt.Sprintf("/proc/%d/net/tcp", pid), fmt.Sprintf("/proc/%d/net/tcp6", pid)} {
		data, err := os.ReadFile(table)
		if err != nil {
			continue
		}
		for i, line := range strings.Split(string(data), "\n") {
			if i == 0 || strings.TrimSpace(line) == "" {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 10 {
				continue
			}
			state, inode := fields[3], fields[9]
			if state == "0A" {
				if _, owned := inodes[inode]; owned {
					return true, fmt.Sprintf("%s local=%s inode=%s", table, fields[1], inode)
				}
			}
		}
	}
	return false, ""
}

// Verify strconv is used across unix/non-unix builds.
var _ = strconv.Itoa
