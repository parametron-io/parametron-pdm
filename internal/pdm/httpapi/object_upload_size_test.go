package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/config"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func newDefaultBodyLimitServer(t *testing.T) (*httptest.Server, *service.Service, *objstore.Local, *objstore.Presigner, model.User, string, string, string) {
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
	objRoot := filepath.Join(dataDir, "objects")
	objects := objstore.NewLocal(objRoot)
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	svc := service.New(st, filepath.Join(dataDir, "git"), objects, presigner)
	token := "test-token"
	runnerToken := "runner-token"
	handler := NewHandler(Config{
		DB:                  db,
		Service:             svc,
		BootstrapToken:      token,
		RunnerToken:         runnerToken,
		BootstrapUser:       user,
		MaxRequestBodyBytes: config.DefaultMaxRequestBodyBytes,
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server, svc, objects, presigner, user, token, runnerToken, objRoot
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func assertNoObjectTempFiles(t *testing.T, objRoot string) {
	t.Helper()
	err := filepath.WalkDir(objRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if strings.Contains(err.Error(), "no such file or directory") {
				return nil
			}
			return err
		}
		if !d.IsDir() && strings.HasPrefix(d.Name(), ".upload-") {
			t.Fatalf("leftover temporary object file: %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(%s): %v", objRoot, err)
	}
}

func setupProjectAndRepoForUpload(t *testing.T, server *httptest.Server, token string, svc *service.Service, user model.User) (model.Project, model.Repository, string) {
	t.Helper()
	ctx := context.Background()
	meta := service.RequestMeta{Origin: audit.OriginAPI}
	project, err := svc.CreateProject(ctx, user, service.CreateProjectInput{Slug: "upload-proj", Name: "Upload Project"}, meta)
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	repo, err := svc.CreateRepository(ctx, user, project.Slug, service.CreateRepositoryInput{Slug: "cad-repo"}, meta)
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repo.ID, 10)
	seed := []byte("seed\n")
	seedDigest := sha256Hex(seed)
	target, err := svc.CreateUploadTarget(ctx, user, repo.ID, seedDigest, int64(len(seed)))
	if err != nil {
		t.Fatalf("CreateUploadTarget seed: %v", err)
	}
	putReq := mustNewRequest(t, http.MethodPut, server.URL+target.UploadURL, bytes.NewReader(seed))
	putReq.ContentLength = int64(len(seed))
	putResp, err := server.Client().Do(putReq)
	if err != nil {
		t.Fatalf("PUT seed: %v", err)
	}
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT seed status = %d, want 200", putResp.StatusCode)
	}
	doAuthJSON := func(method, path string, payload any) []byte {
		body, _ := json.Marshal(payload)
		req := mustNewRequest(t, method, server.URL+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s status = %d body=%s", method, path, resp.StatusCode, string(out))
		}
		return out
	}
	doAuthJSON(http.MethodPost, repoPath+"/checkout", map[string]any{"paths": []string{"README.md"}})
	checkinRaw := doAuthJSON(http.MethodPost, repoPath+"/checkin", map[string]any{
		"base_commit_sha": "",
		"idempotency_key": "seed-commit",
		"changes":         []map[string]any{{"path": "README.md", "action": "add", "sha256": seedDigest}},
	})
	var checkin struct {
		CommitSHA string `json:"commit_sha"`
	}
	if err := json.Unmarshal(checkinRaw, &checkin); err != nil || checkin.CommitSHA == "" {
		t.Fatalf("decode checkin: %s err=%v", string(checkinRaw), err)
	}
	return project, repo, checkin.CommitSHA
}

func TestLocalUploadDefaultBodyLimitAllows5MiBUserAndRunnerURLs(t *testing.T) {
	server, svc, objects, _, user, token, runnerToken, objRoot := newDefaultBodyLimitServer(t)
	ctx := context.Background()
	_, repo, baseCommit := setupProjectAndRepoForUpload(t, server, token, svc, user)

	// 1. User upload URL for a 5 MiB file (> default 1 MiB max_request_body_bytes).
	userPayload := bytes.Repeat([]byte("u"), 5<<20)
	userDigest := sha256Hex(userPayload)
	userTarget, err := svc.CreateUploadTarget(ctx, user, repo.ID, userDigest, int64(len(userPayload)))
	if err != nil {
		t.Fatalf("CreateUploadTarget 5MiB: %v", err)
	}
	if !strings.Contains(userTarget.UploadURL, "size="+strconv.Itoa(len(userPayload))) {
		t.Fatalf("user upload URL missing signed size: %q", userTarget.UploadURL)
	}
	req := mustNewRequest(t, http.MethodPut, server.URL+userTarget.UploadURL, bytes.NewReader(userPayload))
	req.ContentLength = int64(len(userPayload))
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("PUT 5MiB user object: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("user 5MiB upload status = %d body=%s, want 200", resp.StatusCode, string(body))
	}
	stored, err := objects.Read(ctx, userDigest)
	if err != nil || !bytes.Equal(stored, userPayload) {
		t.Fatalf("stored user 5MiB mismatch err=%v len=%d", err, len(stored))
	}

	// 2. Runner artifact upload URL for a 5 MiB file (> default 1 MiB max_request_body_bytes).
	runnerPayload := bytes.Repeat([]byte("r"), 5<<20)
	runnerDigest := sha256Hex(runnerPayload)
	job, err := svc.CreateJob(ctx, user, repo.ID, service.CreateJobInput{CommitSHA: baseCommit}, service.RequestMeta{Origin: audit.OriginAPI})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	regBody, _ := json.Marshal(map[string]any{
		"name": "runner-1", "os": "linux", "engine_version": "dev", "adapters": []string{"freecad"},
		"license_slots": 1, "scope": "global",
	})
	regReq := mustNewRequest(t, http.MethodPost, server.URL+"/api/v1/runner/register", bytes.NewReader(regBody))
	regReq.Header.Set("Authorization", "Bearer "+runnerToken)
	regReq.Header.Set("Content-Type", "application/json")
	regResp, err := server.Client().Do(regReq)
	if err != nil {
		t.Fatalf("register runner: %v", err)
	}
	regOut, _ := io.ReadAll(regResp.Body)
	_ = regResp.Body.Close()
	if regResp.StatusCode != http.StatusOK {
		t.Fatalf("register runner status = %d body=%s", regResp.StatusCode, string(regOut))
	}
	var regRunner struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(regOut, &regRunner); err != nil || regRunner.ID == 0 {
		t.Fatalf("decode runner: %s err=%v", string(regOut), err)
	}
	pickBody, _ := json.Marshal(map[string]any{"runner_id": regRunner.ID})
	pickReq := mustNewRequest(t, http.MethodPost, server.URL+"/api/v1/runner/tasks/pick", bytes.NewReader(pickBody))
	pickReq.Header.Set("Authorization", "Bearer "+runnerToken)
	pickReq.Header.Set("Content-Type", "application/json")
	pickResp, err := server.Client().Do(pickReq)
	if err != nil {
		t.Fatalf("pick task: %v", err)
	}
	pickOut, _ := io.ReadAll(pickResp.Body)
	_ = pickResp.Body.Close()
	if pickResp.StatusCode != http.StatusOK {
		t.Fatalf("pick task status = %d body=%s", pickResp.StatusCode, string(pickOut))
	}
	var picked pickResponseHTTP
	if err := json.Unmarshal(pickOut, &picked); err != nil || picked.Job == nil || picked.Job.ID != job.ID {
		t.Fatalf("decode picked job: %s err=%v", string(pickOut), err)
	}
	targetBody, _ := json.Marshal(map[string]any{"sha256": runnerDigest, "size_bytes": len(runnerPayload)})
	targetReq := mustNewRequest(t, http.MethodPost, server.URL+"/api/v1/runner/jobs/"+strconv.FormatInt(job.ID, 10)+"/objects", bytes.NewReader(targetBody))
	targetReq.Header.Set("Authorization", "Bearer "+picked.Job.JobToken)
	targetReq.Header.Set("Content-Type", "application/json")
	targetResp, err := server.Client().Do(targetReq)
	if err != nil {
		t.Fatalf("create runner upload target: %v", err)
	}
	defer targetResp.Body.Close()
	if targetResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(targetResp.Body)
		t.Fatalf("runner target status = %d body=%s, want 200", targetResp.StatusCode, string(body))
	}
	var runnerTarget service.UploadTarget
	if err := json.NewDecoder(targetResp.Body).Decode(&runnerTarget); err != nil {
		t.Fatalf("decode runner target: %v", err)
	}
	if !strings.Contains(runnerTarget.UploadURL, "size="+strconv.Itoa(len(runnerPayload))) {
		t.Fatalf("runner upload URL missing signed size: %q", runnerTarget.UploadURL)
	}
	rReq := mustNewRequest(t, http.MethodPut, server.URL+runnerTarget.UploadURL, bytes.NewReader(runnerPayload))
	rReq.ContentLength = int64(len(runnerPayload))
	rResp, err := server.Client().Do(rReq)
	if err != nil {
		t.Fatalf("PUT 5MiB runner object: %v", err)
	}
	defer rResp.Body.Close()
	if rResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(rResp.Body)
		t.Fatalf("runner 5MiB upload status = %d body=%s, want 200", rResp.StatusCode, string(body))
	}
	storedRunner, err := objects.Read(ctx, runnerDigest)
	if err != nil || !bytes.Equal(storedRunner, runnerPayload) {
		t.Fatalf("stored runner 5MiB mismatch err=%v len=%d", err, len(storedRunner))
	}

	// 3. Work-item attachment upload URL also includes the signed size.
	issue, err := svc.CreateIssue(ctx, user, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Attachment"}, service.RequestMeta{Origin: audit.OriginAPI})
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	attData := []byte("attachment-data")
	attDigest := sha256Hex(attData)
	attTarget, err := svc.CreateWorkItemAttachmentUploadTarget(ctx, user, repo.ID, issue.Number, service.AddWorkItemAttachmentInput{
		Path: "note.txt", ContentType: "text/plain", SHA256: attDigest, SizeBytes: int64(len(attData)),
	})
	if err != nil {
		t.Fatalf("CreateWorkItemAttachmentUploadTarget: %v", err)
	}
	if !strings.Contains(attTarget.UploadURL, "size="+strconv.Itoa(len(attData))) {
		t.Fatalf("attachment upload URL missing signed size: %q", attTarget.UploadURL)
	}
	attReq := mustNewRequest(t, http.MethodPut, server.URL+attTarget.UploadURL, bytes.NewReader(attData))
	attReq.ContentLength = int64(len(attData))
	attResp, err := server.Client().Do(attReq)
	if err != nil {
		t.Fatalf("PUT attachment object: %v", err)
	}
	defer attResp.Body.Close()
	if attResp.StatusCode != http.StatusOK {
		t.Fatalf("attachment upload status = %d, want 200", attResp.StatusCode)
	}

	// 4. Non-object requests over max_request_body_bytes (1 MiB) still return 413.
	_ = runnerToken
	oversized := bytes.Repeat([]byte("x"), config.DefaultMaxRequestBodyBytes+1)
	otherReq := mustNewRequest(t, http.MethodPost, server.URL+"/api/v1/auth/login", bytes.NewReader(oversized))
	otherReq.Header.Set("Content-Type", "application/json")
	otherReq.ContentLength = int64(len(oversized))
	otherResp, err := server.Client().Do(otherReq)
	if err != nil {
		t.Fatalf("oversized non-object request: %v", err)
	}
	defer otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized non-object status = %d, want 413", otherResp.StatusCode)
	}
	assertNoObjectTempFiles(t, objRoot)
}

type countingReader struct {
	data  []byte
	pos   int
	reads atomic.Int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	r.reads.Add(int64(n))
	return n, nil
}

func TestLocalUploadSizeValidationAndNoLeftovers(t *testing.T) {
	server, svc, objects, presigner, user, token, _, objRoot := newDefaultBodyLimitServer(t)
	ctx := context.Background()
	_, repo, _ := setupProjectAndRepoForUpload(t, server, token, svc, user)

	payload := []byte("exact-ten!")
	digest := sha256Hex(payload)
	target, err := svc.CreateUploadTarget(ctx, user, repo.ID, digest, int64(len(payload)))
	if err != nil {
		t.Fatalf("CreateUploadTarget: %v", err)
	}
	parsed, _ := url.Parse(target.UploadURL)
	q := parsed.Query()

	t.Run("changed size in URL is forbidden", func(t *testing.T) {
		tampered := *parsed
		tq := tampered.Query()
		tq.Set("size", strconv.Itoa(len(payload)+100))
		tampered.RawQuery = tq.Encode()
		req := mustNewRequest(t, http.MethodPut, server.URL+tampered.String(), bytes.NewReader(bytes.Repeat([]byte("a"), len(payload)+100)))
		req.ContentLength = int64(len(payload) + 100)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("tampered PUT: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("tampered size status = %d, want 403", resp.StatusCode)
		}
		if _, statErr := objects.Stat(ctx, digest); statErr == nil {
			t.Fatal("tampered upload created object")
		}
		assertNoObjectTempFiles(t, objRoot)
	})

	t.Run("old unsized PUT URL is forbidden", func(t *testing.T) {
		unsizedURL, _, err := presigner.PresignedURL("PUT", digest, time.Now().UTC())
		if err != nil {
			t.Fatalf("PresignedURL: %v", err)
		}
		req := mustNewRequest(t, http.MethodPut, server.URL+unsizedURL, bytes.NewReader(payload))
		req.ContentLength = int64(len(payload))
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("unsized PUT: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("unsized status = %d, want 403", resp.StatusCode)
		}
		if _, statErr := objects.Stat(ctx, digest); statErr == nil {
			t.Fatal("unsized upload created object")
		}
		assertNoObjectTempFiles(t, objRoot)
	})

	t.Run("wrong Content-Length refused before writing", func(t *testing.T) {
		for _, cl := range []int{len(payload) - 1, len(payload) + 1} {
			body := bytes.Repeat([]byte("x"), cl)
			req := mustNewRequest(t, http.MethodPut, server.URL+target.UploadURL, bytes.NewReader(body))
			req.ContentLength = int64(cl)
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatalf("wrong CL=%d PUT: %v", cl, err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("wrong CL=%d status = %d, want 400", cl, resp.StatusCode)
			}
		}
		if _, statErr := objects.Stat(ctx, digest); statErr == nil {
			t.Fatal("wrong Content-Length upload created object")
		}
		assertNoObjectTempFiles(t, objRoot)
	})

	t.Run("missing Content-Length refused with 411", func(t *testing.T) {
		// Chunked transfer encoding (r.ContentLength == -1).
		pr, pw := io.Pipe()
		go func() {
			defer pw.Close()
			_, _ = pw.Write(payload)
		}()
		req := mustNewRequest(t, http.MethodPut, server.URL+target.UploadURL, pr)
		req.ContentLength = -1
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("chunked PUT: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusLengthRequired {
			t.Fatalf("chunked status = %d, want 411", resp.StatusCode)
		}

		// Raw HTTP PUT without Content-Length or Transfer-Encoding header.
		conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("PUT " + target.UploadURL + " HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"))
		rawResp, err := io.ReadAll(conn)
		if err != nil {
			t.Fatalf("read raw response: %v", err)
		}
		if !strings.HasPrefix(string(rawResp), "HTTP/1.1 411 ") {
			t.Fatalf("raw missing CL response = %q, want 411", string(rawResp))
		}
		if _, statErr := objects.Stat(ctx, digest); statErr == nil {
			t.Fatal("missing Content-Length upload created object")
		}
		assertNoObjectTempFiles(t, objRoot)
	})

	t.Run("too many bytes stopped immediately without leftovers", func(t *testing.T) {
		// Send signedSize + 1024 bytes directly to Service.PutObject and confirm
		// reading stops right after the extra byte.
		reader := &countingReader{data: bytes.Repeat([]byte("z"), len(payload)+1024)}
		_, err := svc.PutObject(ctx, digest, q.Get("size"), q.Get("expires"), q.Get("signature"), reader)
		if model.Code(err) != "size_mismatch" {
			t.Fatalf("too-many-bytes code = %q (err=%v), want size_mismatch", model.Code(err), err)
		}
		if got := reader.reads.Load(); got > int64(len(payload)+1) {
			t.Fatalf("read %d bytes, want stop at %d", got, len(payload)+1)
		}
		if _, statErr := objects.Stat(ctx, digest); statErr == nil {
			t.Fatal("too-many-bytes upload created object")
		}
		assertNoObjectTempFiles(t, objRoot)
	})

	t.Run("too few bytes refused without leftovers", func(t *testing.T) {
		// Even if the shorter payload matches the signed SHA-256, it must be rejected.
		shortData := []byte("short")
		shortDigest := sha256Hex(shortData)
		shortTarget, err := svc.CreateUploadTarget(ctx, user, repo.ID, shortDigest, int64(len(shortData)+5))
		if err != nil {
			t.Fatalf("CreateUploadTarget short: %v", err)
		}
		sp, _ := url.Parse(shortTarget.UploadURL)
		sq := sp.Query()
		if _, err := svc.PutObject(ctx, shortDigest, sq.Get("size"), sq.Get("expires"), sq.Get("signature"), bytes.NewReader(shortData)); model.Code(err) != "size_mismatch" {
			t.Fatalf("too-few-bytes code = %q (err=%v), want size_mismatch", model.Code(err), err)
		}
		if _, statErr := objects.Stat(ctx, shortDigest); statErr == nil {
			t.Fatal("too-few-bytes upload created object")
		}

		// Truncated HTTP body (client announces Content-Length = 10, closes after 4 bytes).
		conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		_, _ = conn.Write([]byte("PUT " + target.UploadURL + " HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\nConnection: close\r\n\r\nabcd"))
		_ = conn.Close()
		time.Sleep(50 * time.Millisecond)
		if _, statErr := objects.Stat(ctx, digest); statErr == nil {
			t.Fatal("truncated HTTP upload created object")
		}
		assertNoObjectTempFiles(t, objRoot)
	})

	t.Run("empty file succeeds with Content-Length 0", func(t *testing.T) {
		emptyDigest := sha256Hex(nil)
		emptyTarget, err := svc.CreateUploadTarget(ctx, user, repo.ID, emptyDigest, 0)
		if err != nil {
			t.Fatalf("CreateUploadTarget empty: %v", err)
		}
		req := mustNewRequest(t, http.MethodPut, server.URL+emptyTarget.UploadURL, http.NoBody)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("PUT empty: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("empty status = %d body=%s, want 200", resp.StatusCode, string(body))
		}
		stored, err := objects.Read(ctx, emptyDigest)
		if err != nil || len(stored) != 0 {
			t.Fatalf("stored empty = %d bytes err=%v", len(stored), err)
		}
		assertNoObjectTempFiles(t, objRoot)
	})
}
