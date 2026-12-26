package objstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testS3AccessKey = "test-access-key"
	testS3SecretKey = "test-secret-key"
	testS3Region    = "us-east-1"
	testS3Bucket    = "pdm-objects"
)

type fakeS3Object struct {
	data         []byte
	lastModified time.Time
}

type fakeS3State struct {
	mu          sync.Mutex
	objects     map[string]fakeS3Object
	pageSize    int
	failStatus  int
	failCount   int
	requests    int
	putAttempts int
	verifyAuth  bool
}

type fakeS3Server struct {
	state  *fakeS3State
	server *httptest.Server
}

func newFakeS3Server(t *testing.T, tls bool) *fakeS3Server {
	t.Helper()
	state := &fakeS3State{objects: map[string]fakeS3Object{}, verifyAuth: true}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state.serve(t, w, r)
	})
	if tls {
		srv := httptest.NewTLSServer(handler)
		t.Cleanup(srv.Close)
		return &fakeS3Server{state: state, server: srv}
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &fakeS3Server{state: state, server: srv}
}

func (s *fakeS3State) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests++
	if r.Method == http.MethodPut {
		s.putAttempts++
	}
	if s.failCount > 0 && s.failStatus != 0 {
		s.failCount--
		status := s.failStatus
		s.mu.Unlock()
		s.writeError(w, status, "InjectedFailure", "injected s3 failure")
		return
	}
	verify := s.verifyAuth
	s.mu.Unlock()
	if verify {
		if err := s.verifyRequest(r); err != nil {
			s.writeError(w, http.StatusForbidden, "SignatureDoesNotMatch", err.Error())
			return
		}
	}
	// Path style /bucket/key or virtual-host /key; HEAD bucket path /bucket.
	path := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.SplitN(path, "/", 2)
	bucket := testS3Bucket
	key := ""
	if len(parts) == 2 {
		bucket = parts[0]
		key = parts[1]
	} else if len(parts) == 1 && parts[0] != "" && strings.HasPrefix(r.Host, testS3Bucket+".") {
		key = parts[0]
	} else if len(parts) == 1 && parts[0] != "" {
		// Could be /bucket (bucket health check) or virtual host /key.
		if parts[0] == testS3Bucket {
			bucket = parts[0]
		} else {
			key = parts[0]
		}
	}
	if bucket != testS3Bucket {
		s.writeError(w, http.StatusNotFound, "NoSuchBucket", "bucket not found")
		return
	}
	switch {
	case key == "" && (r.Method == http.MethodHead || r.Method == http.MethodGet):
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			s.handleList(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	case r.Method == http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "MalformedBody", "read body failed")
			return
		}
		s.mu.Lock()
		if _, exists := s.objects[key]; !exists {
			s.objects[key] = fakeS3Object{data: body, lastModified: time.Now().UTC().Truncate(time.Second)}
		}
		lastModified := s.objects[key].lastModified
		s.mu.Unlock()
		w.Header().Set("Last-Modified", lastModified.Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodHead:
		s.mu.Lock()
		object, exists := s.objects[key]
		s.mu.Unlock()
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(object.data)))
		w.Header().Set("Last-Modified", object.lastModified.Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet:
		s.mu.Lock()
		object, exists := s.objects[key]
		s.mu.Unlock()
		if !exists {
			s.writeError(w, http.StatusNotFound, "NoSuchKey", "object not found")
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(object.data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(object.data)
	case r.Method == http.MethodDelete:
		s.mu.Lock()
		delete(s.objects, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		s.writeError(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "method not allowed")
	}
}

func (s *fakeS3State) handleList(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	keys := make([]string, 0, len(s.objects))
	for key := range s.objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	start := 0
	if token := r.URL.Query().Get("continuation-token"); token != "" {
		fmt.Sscanf(token, "%d", &start)
	}
	pageSize := s.pageSize
	if pageSize <= 0 {
		pageSize = 1000
	}
	end := start + pageSize
	if end > len(keys) {
		end = len(keys)
	}
	type listEntry struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	}
	type listResult struct {
		XMLName               xml.Name    `xml:"ListBucketResult"`
		IsTruncated           bool        `xml:"IsTruncated"`
		NextContinuationToken string      `xml:"NextContinuationToken,omitempty"`
		Contents              []listEntry `xml:"Contents"`
	}
	result := listResult{IsTruncated: end < len(keys)}
	if result.IsTruncated {
		result.NextContinuationToken = fmt.Sprintf("%d", end)
	}
	for _, key := range keys[start:end] {
		object := s.objects[key]
		result.Contents = append(result.Contents, listEntry{
			Key: key, Size: int64(len(object.data)), LastModified: object.lastModified.Format(time.RFC3339),
		})
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(result)
}

func (s *fakeS3State) writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, message)
}

func (s *fakeS3State) verifyRequest(r *http.Request) error {
	if r.Header.Get("Authorization") != "" {
		return verifyHeaderSignature(r, testS3AccessKey, testS3SecretKey, testS3Region)
	}
	if r.URL.Query().Get("X-Amz-Algorithm") != "" {
		return verifyQuerySignature(r, testS3AccessKey, testS3SecretKey, testS3Region, time.Now().UTC())
	}
	return errors.New("missing authentication")
}

func expectedPresignKey(secret, shortDate, region string) []byte {
	mac := func(key []byte, data string) []byte {
		h := hmac.New(sha256.New, key)
		_, _ = h.Write([]byte(data))
		return h.Sum(nil)
	}
	dateKey := mac([]byte("AWS4"+secret), shortDate)
	regionKey := mac(dateKey, region)
	serviceKey := mac(regionKey, "s3")
	return mac(serviceKey, "aws4_request")
}

func verifyQuerySignature(r *http.Request, accessKey, secret, region string, now time.Time) error {
	query := r.URL.Query()
	if query.Get("X-Amz-Algorithm") != s3Algorithm {
		return errors.New("unexpected algorithm")
	}
	credential := query.Get("X-Amz-Credential")
	parts := strings.Split(credential, "/")
	if len(parts) != 5 || parts[0] != accessKey || len(parts[1]) != 8 || parts[2] != region || parts[3] != "s3" || parts[4] != "aws4_request" {
		return errors.New("unexpected credential scope")
	}
	amzDate := query.Get("X-Amz-Date")
	parsed, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil {
		return errors.New("invalid date")
	}
	expires, err := time.ParseDuration(query.Get("X-Amz-Expires") + "s")
	if err != nil || parsed.Add(expires).Before(now) {
		return errors.New("expired")
	}
	if query.Get("X-Amz-SignedHeaders") != "host" {
		return errors.New("unexpected signed headers")
	}
	params := map[string]string{}
	for key, list := range query {
		if key == "X-Amz-Signature" || len(list) == 0 {
			continue
		}
		params[key] = list[0]
	}
	canonicalQuery := canonicalQueryString(params)
	canonicalRequest := strings.Join([]string{
		r.Method, r.URL.EscapedPath(), canonicalQuery, "host:" + r.Host + "\n", "host", "UNSIGNED-PAYLOAD",
	}, "\n")
	scope := parts[1] + "/" + parts[2] + "/" + parts[3] + "/" + parts[4]
	stringToSign := strings.Join([]string{s3Algorithm, amzDate, scope, sha256HexBytes([]byte(canonicalRequest))}, "\n")
	signature := hex.EncodeToString(hmacSHA256(expectedPresignKey(secret, parts[1], region), stringToSign))
	if !hmac.Equal([]byte(signature), []byte(query.Get("X-Amz-Signature"))) {
		return errors.New("signature mismatch")
	}
	return nil
}

func verifyHeaderSignature(r *http.Request, accessKey, secret, region string) error {
	authorization := r.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, s3Algorithm+" ") {
		return errors.New("bad scheme")
	}
	fields := map[string]string{}
	for _, part := range strings.Split(strings.TrimPrefix(authorization, s3Algorithm+" "), ",") {
		part = strings.TrimSpace(part)
		kv := strings.SplitN(part, "=", 2)
		if len(kv) == 2 {
			fields[kv[0]] = kv[1]
		}
	}
	credentialParts := strings.Split(fields["Credential"], "/")
	if len(credentialParts) != 5 || credentialParts[0] != accessKey || len(credentialParts[1]) != 8 ||
		credentialParts[2] != region || credentialParts[3] != "s3" || credentialParts[4] != "aws4_request" {
		return errors.New("unexpected credential scope")
	}
	signedHeaders := strings.Split(fields["SignedHeaders"], ";")
	headerValues := map[string]string{
		"host":                 r.Host,
		"x-amz-content-sha256": r.Header.Get("X-Amz-Content-Sha256"),
		"x-amz-date":           r.Header.Get("X-Amz-Date"),
	}
	if token := r.Header.Get("X-Amz-Security-Token"); token != "" {
		headerValues["x-amz-security-token"] = token
	}
	var canonicalHeaders strings.Builder
	for _, name := range signedHeaders {
		canonicalHeaders.WriteString(name + ":" + strings.TrimSpace(headerValues[name]) + "\n")
	}
	payloadHash := headerValues["x-amz-content-sha256"]
	if payloadHash == "" {
		return errors.New("missing payload hash")
	}
	canonicalRequest := strings.Join([]string{
		r.Method, r.URL.EscapedPath(), canonicalQueryFromURL(r.URL), canonicalHeaders.String(),
		strings.Join(signedHeaders, ";"), payloadHash,
	}, "\n")
	amzDate := headerValues["x-amz-date"]
	scope := strings.Join(credentialParts[1:], "/")
	stringToSign := strings.Join([]string{s3Algorithm, amzDate, scope, sha256HexBytes([]byte(canonicalRequest))}, "\n")
	signature := hex.EncodeToString(hmacSHA256(expectedPresignKey(secret, credentialParts[1], region), stringToSign))
	if !hmac.Equal([]byte(signature), []byte(fields["Signature"])) {
		return errors.New("signature mismatch")
	}
	return nil
}

func newTestS3Store(t *testing.T, fake *fakeS3Server) *S3 {
	t.Helper()
	client := fake.server.Client()
	store, err := NewS3(S3Config{
		Endpoint: fake.server.URL, Bucket: testS3Bucket, Region: testS3Region,
		AccessKeyID: testS3AccessKey, SecretAccessKey: testS3SecretKey,
		PathStyle: true, UseTLS: strings.HasPrefix(fake.server.URL, "https://"),
		Timeout: 5 * time.Second, Retries: 0, HTTPClient: client,
		RetryBaseDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}
	return store
}

func TestS3PutOpenReadStatDeleteListAndPagination(t *testing.T) {
	fake := newFakeS3Server(t, false)
	fake.state.pageSize = 1
	store := newTestS3Store(t, fake)
	ctx := context.Background()

	contents := []string{"first-object", "second-object", "third-object"}
	digests := make([]string, 0, len(contents))
	for _, content := range contents {
		digest := digestOf(content)
		digests = append(digests, digest)
		info, err := store.Put(ctx, digest, strings.NewReader(content))
		if err != nil {
			t.Fatalf("Put(%q): %v", content, err)
		}
		if info.SHA256 != digest || info.SizeBytes != int64(len(content)) {
			t.Fatalf("Put info = %+v", info)
		}
	}
	// Content-addressed keys are <aa>/<sha256>; existing objects are immutable.
	fake.state.mu.Lock()
	if _, exists := fake.state.objects[objectKey(digests[0])]; !exists {
		t.Fatalf("expected object key %s", objectKey(digests[0]))
	}
	// Non-content-addressed keys are ignored by List.
	fake.state.objects["other/junk"] = fakeS3Object{data: []byte("junk"), lastModified: time.Now().UTC()}
	fake.state.mu.Unlock()
	if _, err := store.Put(ctx, digests[0], strings.NewReader("ignored-new-content")); err != nil {
		t.Fatalf("idempotent Put: %v", err)
	}
	read, err := store.Read(ctx, digests[0])
	if err != nil || string(read) != contents[0] {
		t.Fatalf("Read existing = %q err=%v", read, err)
	}
	opened, err := store.Open(ctx, digests[1])
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	openedBytes, _ := io.ReadAll(opened)
	_ = opened.Close()
	if string(openedBytes) != contents[1] {
		t.Fatalf("Open content = %q", openedBytes)
	}
	stat, err := store.Stat(ctx, digests[2])
	if err != nil || stat.SHA256 != digests[2] || stat.SizeBytes != int64(len(contents[2])) {
		t.Fatalf("Stat = %+v err=%v", stat, err)
	}
	listed, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	sorted := append([]string(nil), digests...)
	sort.Strings(sorted)
	if len(listed) != len(sorted) {
		t.Fatalf("List returned %d objects, want %d: %+v", len(listed), len(sorted), listed)
	}
	for i, digest := range sorted {
		if listed[i].SHA256 != digest {
			t.Fatalf("List[%d] = %q, want %q", i, listed[i].SHA256, digest)
		}
	}
	if err := store.Check(ctx); err != nil {
		t.Fatalf("Check: %v", err)
	}
	if err := store.Delete(ctx, digests[0]); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := store.Stat(ctx, digests[0]); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Stat deleted err=%v", err)
	}
	if err := store.Delete(ctx, digests[0]); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("double Delete err=%v", err)
	}
}

func TestS3DigestVerificationCorruptionValidationAndErrorMapping(t *testing.T) {
	fake := newFakeS3Server(t, false)
	store := newTestS3Store(t, fake)
	ctx := context.Background()
	if _, err := store.Put(ctx, digestOf("expected"), strings.NewReader("actual")); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("mismatch err=%v", err)
	}
	if _, err := store.Put(ctx, "bad-digest", strings.NewReader("x")); !errors.Is(err, ErrInvalidDigest) {
		t.Fatalf("invalid digest err=%v", err)
	}
	if _, err := store.Stat(ctx, "bad-digest"); !errors.Is(err, ErrInvalidDigest) {
		t.Fatalf("stat invalid digest err=%v", err)
	}
	if _, err := store.Read(ctx, digestOf("missing")); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("missing read err=%v", err)
	}
	// Corrupt stored content is detected by Read.
	digest := digestOf("original")
	fake.state.mu.Lock()
	fake.state.objects[objectKey(digest)] = fakeS3Object{data: []byte("corrupt"), lastModified: time.Now().UTC()}
	fake.state.mu.Unlock()
	if _, err := store.Read(ctx, digest); !errors.Is(err, ErrObjectCorrupt) {
		t.Fatalf("corrupt read err=%v", err)
	}
	// Non-retryable backend errors map deterministically.
	fake.state.mu.Lock()
	fake.state.failStatus = http.StatusForbidden
	fake.state.failCount = 1
	fake.state.mu.Unlock()
	if _, err := store.Stat(ctx, digestOf("other")); !errors.Is(err, ErrBackendFailure) {
		t.Fatalf("forbidden stat err=%v", err)
	}
	// Signature rejection maps to backend failure.
	bad, err := NewS3(S3Config{
		Endpoint: fake.server.URL, Bucket: testS3Bucket, Region: testS3Region,
		AccessKeyID: testS3AccessKey, SecretAccessKey: "wrong-secret", PathStyle: true, Retries: 0,
		HTTPClient: fake.server.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3 bad: %v", err)
	}
	if _, err := bad.Stat(ctx, digestOf("other")); !errors.Is(err, ErrBackendFailure) {
		t.Fatalf("bad signature stat err=%v", err)
	}
}

func TestS3RetriesTimeoutAndContextCancellation(t *testing.T) {
	fake := newFakeS3Server(t, false)
	store := newTestS3Store(t, fake)
	store.cfg.Retries = 2
	ctx := context.Background()
	digest := digestOf("retry-content")
	fake.state.mu.Lock()
	fake.state.failStatus = http.StatusServiceUnavailable
	fake.state.failCount = 2
	fake.state.mu.Unlock()
	if _, err := store.Put(ctx, digest, strings.NewReader("retry-content")); err != nil {
		t.Fatalf("Put with retries: %v", err)
	}
	fake.state.mu.Lock()
	requestsBefore := fake.state.requests
	fake.state.failStatus = http.StatusInternalServerError
	fake.state.failCount = 10
	fake.state.mu.Unlock()
	if _, err := store.Put(ctx, digestOf("always-fails"), strings.NewReader("always-fails")); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("persistent failure err=%v", err)
	}
	fake.state.mu.Lock()
	requestsAfter := fake.state.requests - requestsBefore
	fake.state.failCount = 0
	fake.state.mu.Unlock()
	if requestsAfter != 3 {
		t.Fatalf("persistent failure attempts=%d, want 3", requestsAfter)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Stat(cancelled, digest); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled stat err=%v", err)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(80 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()
	timeoutStore, err := NewS3(S3Config{
		Endpoint: slow.URL, Bucket: testS3Bucket, Region: testS3Region,
		AccessKeyID: testS3AccessKey, SecretAccessKey: testS3SecretKey,
		PathStyle: true, Timeout: 15 * time.Millisecond, Retries: 0,
	})
	if err != nil {
		t.Fatalf("NewS3 timeout: %v", err)
	}
	if _, err := timeoutStore.Stat(ctx, digest); !errors.Is(err, ErrBackendUnavailable) {
		t.Fatalf("timeout stat err=%v", err)
	}
}

func TestS3PresignedURLsSignatureExpiryIAMAndDirectFlow(t *testing.T) {
	fake := newFakeS3Server(t, false)
	store := newTestS3Store(t, fake)
	presigner := NewS3Presigner(store, 5*time.Minute)
	now := time.Now().UTC().Truncate(time.Second)
	digest := digestOf("direct upload content")

	putURL, expiresAt, err := presigner.PresignedURL("PUT", digest, now)
	if err != nil {
		t.Fatalf("PresignedURL PUT: %v", err)
	}
	if !expiresAt.Equal(now.Add(5 * time.Minute)) {
		t.Fatalf("expiresAt = %v", expiresAt)
	}
	parsed, err := url.Parse(putURL)
	if err != nil {
		t.Fatalf("parse presigned URL: %v", err)
	}
	query := parsed.Query()
	if query.Get("X-Amz-Algorithm") != s3Algorithm || query.Get("X-Amz-Expires") != "300" ||
		query.Get("X-Amz-SignedHeaders") != "host" || !strings.Contains(query.Get("X-Amz-Credential"), testS3AccessKey+"/") ||
		query.Get("X-Amz-Signature") == "" {
		t.Fatalf("unexpected presigned query: %v", query)
	}
	if parsed.Path != "/"+testS3Bucket+"/"+objectKey(digest) {
		t.Fatalf("presigned path = %q", parsed.Path)
	}
	req, _ := http.NewRequest(http.MethodPut, putURL, strings.NewReader("direct upload content"))
	resp, err := fake.server.Client().Do(req)
	if err != nil {
		t.Fatalf("direct presigned PUT: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("presigned PUT status=%d", resp.StatusCode)
	}
	getURL, _, err := presigner.PresignedURL("GET", digest, now)
	if err != nil {
		t.Fatalf("PresignedURL GET: %v", err)
	}
	resp, err = fake.server.Client().Get(getURL)
	if err != nil {
		t.Fatalf("direct presigned GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "direct upload content" {
		t.Fatalf("presigned GET status=%d body=%q", resp.StatusCode, body)
	}
	// Tampered presigned URL is rejected by the fake.
	tampered := strings.Replace(putURL, "X-Amz-Signature=", "X-Amz-Signature=00", 1)
	req, _ = http.NewRequest(http.MethodPut, tampered, strings.NewReader("x"))
	resp, err = fake.server.Client().Do(req)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("tampered presigned status=%d, want 403", resp.StatusCode)
		}
	}
	// Deterministic for fixed clock, method-bound, validation boundaries.
	fixed := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	first, _, err := presigner.PresignedURL("GET", digest, fixed)
	if err != nil {
		t.Fatalf("fixed presign: %v", err)
	}
	second, _, err := presigner.PresignedURL("GET", digest, fixed)
	if err != nil || first != second {
		t.Fatalf("presign not deterministic: %q vs %q err=%v", first, second, err)
	}
	putFixed, _, _ := presigner.PresignedURL("PUT", digest, fixed)
	if putFixed == first {
		t.Fatal("presign method binding missing")
	}
	if _, _, err := presigner.PresignedURL("POST", digest, fixed); err == nil {
		t.Fatal("expected unsupported method error")
	}
	if _, _, err := presigner.PresignedURL("GET", "bad", fixed); !errors.Is(err, ErrInvalidDigest) {
		t.Fatalf("invalid digest presign err=%v", err)
	}
	if _, err := NewS3(S3Config{Endpoint: fake.server.URL, Bucket: testS3Bucket, AccessKeyID: "a", SecretAccessKey: "b", PresignTTL: 8 * 24 * time.Hour}); err == nil {
		t.Fatal("expected presign ttl limit error")
	}
}

func TestS3PathStyleVirtualHostTLSAndConfigValidation(t *testing.T) {
	virtual, err := NewS3(S3Config{
		Endpoint: "https://s3.example.test", Bucket: testS3Bucket, Region: testS3Region,
		AccessKeyID: testS3AccessKey, SecretAccessKey: testS3SecretKey, PathStyle: false, UseTLS: true,
	})
	if err != nil {
		t.Fatalf("NewS3 virtual: %v", err)
	}
	digest := digestOf("virtual")
	urlText, _, err := NewS3Presigner(virtual, time.Minute).PresignedURL("GET", digest, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("virtual presign: %v", err)
	}
	parsed, _ := url.Parse(urlText)
	if parsed.Host != testS3Bucket+".s3.example.test" || parsed.Path != "/"+objectKey(digest) {
		t.Fatalf("virtual host URL = %s", urlText)
	}
	// TLS endpoint with credentials from config (secret file handled by config pkg).
	tlsFake := newFakeS3Server(t, true)
	tlsStore, err := NewS3(S3Config{
		Endpoint: tlsFake.server.URL, Bucket: testS3Bucket, Region: testS3Region,
		AccessKeyID: testS3AccessKey, SecretAccessKey: testS3SecretKey,
		PathStyle: true, UseTLS: true, HTTPClient: tlsFake.server.Client(), Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewS3 TLS: %v", err)
	}
	content := "tls-object"
	tlsDigest := digestOf(content)
	if _, err := tlsStore.Put(context.Background(), tlsDigest, strings.NewReader(content)); err != nil {
		t.Fatalf("TLS Put: %v", err)
	}
	got, err := tlsStore.Read(context.Background(), tlsDigest)
	if err != nil || string(got) != content {
		t.Fatalf("TLS Read = %q err=%v", got, err)
	}
	for _, cfg := range []S3Config{
		{Endpoint: "", Bucket: testS3Bucket, AccessKeyID: "a", SecretAccessKey: "b"},
		{Endpoint: "ftp://example.test", Bucket: testS3Bucket, AccessKeyID: "a", SecretAccessKey: "b"},
		{Endpoint: "http://example.test/path", Bucket: testS3Bucket, AccessKeyID: "a", SecretAccessKey: "b"},
		{Endpoint: "http://example.test", Bucket: "Bad Bucket", AccessKeyID: "a", SecretAccessKey: "b"},
		{Endpoint: "http://example.test", Bucket: testS3Bucket, AccessKeyID: "", SecretAccessKey: "b"},
		{Endpoint: "http://example.test", Bucket: testS3Bucket, AccessKeyID: "a", SecretAccessKey: ""},
		{Endpoint: "http://example.test", Bucket: testS3Bucket, AccessKeyID: "a", SecretAccessKey: "b", Retries: -1},
	} {
		if _, err := NewS3(cfg); err == nil {
			t.Fatalf("expected NewS3 validation error for %+v", cfg)
		}
	}
	_ = bytes.NewReader
}
