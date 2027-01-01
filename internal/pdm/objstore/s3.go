package objstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

var (
	_ Store         = (*S3)(nil)
	_ HealthChecker = (*S3)(nil)
)

// S3Config configures the S3/MinIO-compatible object storage adapter.
type S3Config struct {
	Endpoint        string
	Bucket          string
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	PathStyle       bool
	UseTLS          bool
	Timeout         time.Duration
	Retries         int
	PresignTTL      time.Duration
	RetryBaseDelay  time.Duration
	HTTPClient      *http.Client
	Clock           func() time.Time
}

// S3 is a content-addressed object store backed by S3-compatible APIs.
type S3 struct {
	cfg            S3Config
	endpoint       *url.URL
	client         *http.Client
	clock          func() time.Time
	retryBaseDelay time.Duration
}

// Describe reports the safe S3 backend description without credentials.
func (s *S3) Describe() StorageDescription {
	return StorageDescription{
		Type: "s3", Address: s.cfg.Endpoint, Bucket: s.cfg.Bucket,
		AccessKeySet: strings.TrimSpace(s.cfg.AccessKeyID) != "",
	}
}

func (s *S3) adminTestObjectURL() *url.URL {
	u := &url.URL{Scheme: s.endpoint.Scheme}
	if s.cfg.PathStyle {
		u.Host = s.endpoint.Host
		u.Path = "/" + s.cfg.Bucket + "/" + ServerStorageTestObjectName
	} else {
		u.Host = s.cfg.Bucket + "." + s.endpoint.Host
		u.Path = "/" + ServerStorageTestObjectName
	}
	return u
}

// PutAdminStorageTestObject writes the reserved admin self-test object outside
// the content-addressed hash namespace.
func (s *S3) PutAdminStorageTestObject(ctx context.Context, data []byte) error {
	sum := sha256.Sum256(data)
	payloadHash := hex.EncodeToString(sum[:])
	bodyFactory := func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	resp, err := s.doRequest(ctx, http.MethodPut, s.adminTestObjectURL(), bodyFactory, int64(len(data)), payloadHash, map[string]string{
		"Content-Type": "application/octet-stream",
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mapS3StatusError(resp)
	}
	return nil
}

// ReadAdminStorageTestObject reads the reserved admin self-test object.
func (s *S3) ReadAdminStorageTestObject(ctx context.Context) ([]byte, error) {
	resp, err := s.doRequest(ctx, http.MethodGet, s.adminTestObjectURL(), nil, 0, emptyPayloadSHA256, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, ErrObjectNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, mapS3StatusError(resp)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("%w: read admin test object", ErrBackendUnavailable)
	}
	return data, nil
}

// DeleteAdminStorageTestObject removes the reserved admin self-test object.
func (s *S3) DeleteAdminStorageTestObject(ctx context.Context) error {
	resp, err := s.doRequest(ctx, http.MethodDelete, s.adminTestObjectURL(), nil, 0, emptyPayloadSHA256, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrObjectNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mapS3StatusError(resp)
	}
	return nil
}

type s3StatusError struct {
	Status  int
	Code    string
	Message string
}

func (e *s3StatusError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("s3 returned status %d (%s)", e.Status, e.Code)
	}
	return fmt.Sprintf("s3 returned status %d", e.Status)
}

func validBucketName(bucket string) bool {
	if len(bucket) == 0 || len(bucket) > 63 {
		return false
	}
	for i, char := range bucket {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '.' || char == '-' || char == '_' {
			continue
		}
		if i == 0 && char >= 'A' && char <= 'Z' {
			continue
		}
		return false
	}
	return !strings.Contains(bucket, "..") && !strings.HasPrefix(bucket, ".") && !strings.HasSuffix(bucket, ".")
}

// NewS3 validates configuration and constructs an S3-compatible adapter.
func NewS3(cfg S3Config) (*S3, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		return nil, fmt.Errorf("%w: s3 endpoint is required", ErrBackendFailure)
	}
	if !strings.Contains(endpoint, "://") {
		scheme := "https"
		if !cfg.UseTLS {
			scheme = "http"
		}
		endpoint = scheme + "://" + endpoint
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return nil, fmt.Errorf("%w: invalid s3 endpoint", ErrBackendFailure)
	}
	parsed.Path = ""
	cfg.Endpoint = parsed.Scheme + "://" + parsed.Host
	cfg.Bucket = strings.TrimSpace(cfg.Bucket)
	if !validBucketName(cfg.Bucket) {
		return nil, fmt.Errorf("%w: invalid s3 bucket", ErrBackendFailure)
	}
	cfg.Region = strings.TrimSpace(cfg.Region)
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	cfg.AccessKeyID = strings.TrimSpace(cfg.AccessKeyID)
	cfg.SecretAccessKey = strings.TrimSpace(cfg.SecretAccessKey)
	if cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		return nil, fmt.Errorf("%w: s3 credentials are required", ErrBackendFailure)
	}
	if cfg.Retries < 0 {
		return nil, fmt.Errorf("%w: s3 retries must be non-negative", ErrBackendFailure)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.PresignTTL <= 0 {
		cfg.PresignTTL = DefaultPresignTTL
	}
	if cfg.PresignTTL > 7*24*time.Hour {
		return nil, fmt.Errorf("%w: s3 presign ttl exceeds seven days", ErrBackendFailure)
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: cfg.Timeout}
	}
	clock := cfg.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	delay := cfg.RetryBaseDelay
	if delay <= 0 {
		delay = 50 * time.Millisecond
	}
	return &S3{
		cfg:            cfg,
		endpoint:       parsed,
		client:         client,
		clock:          clock,
		retryBaseDelay: delay,
	}, nil
}

func objectKey(digest string) string {
	return digest[:2] + "/" + digest
}

func (s *S3) objectURL(digest string) *url.URL {
	key := objectKey(digest)
	u := &url.URL{Scheme: s.endpoint.Scheme}
	if s.cfg.PathStyle {
		u.Host = s.endpoint.Host
		u.Path = "/" + s.cfg.Bucket + "/" + key
	} else {
		u.Host = s.cfg.Bucket + "." + s.endpoint.Host
		u.Path = "/" + key
	}
	return u
}

func (s *S3) bucketURL() *url.URL {
	u := &url.URL{Scheme: s.endpoint.Scheme, Path: "/"}
	if s.cfg.PathStyle {
		u.Host = s.endpoint.Host
		u.Path = "/" + s.cfg.Bucket
	} else {
		u.Host = s.cfg.Bucket + "." + s.endpoint.Host
	}
	return u
}

func (s *S3) validateDigest(digest string) error {
	if !digestPattern.MatchString(digest) {
		return ErrInvalidDigest
	}
	return nil
}

// Check verifies bucket reachability for readiness checks.
func (s *S3) Check(ctx context.Context) error {
	resp, err := s.doRequest(ctx, http.MethodHead, s.bucketURL(), nil, 0, emptyPayloadSHA256, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	return fmt.Errorf("%w: bucket health check failed with status %d", ErrBackendUnavailable, resp.StatusCode)
}

// Put verifies reader content against expectedSHA256 before uploading it to
// the content-addressed S3 key. Existing objects are immutable and returned.
func (s *S3) Put(ctx context.Context, expectedSHA256 string, reader io.Reader) (Info, error) {
	if err := s.validateDigest(expectedSHA256); err != nil {
		return Info{}, err
	}
	if reader == nil {
		return Info{}, fmt.Errorf("object reader must not be nil")
	}
	if info, err := s.Stat(ctx, expectedSHA256); err == nil {
		return info, nil
	} else if !errors.Is(err, ErrObjectNotFound) {
		return Info{}, err
	}
	ctxCheck := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	}
	tmp, err := os.CreateTemp("", "parametron-s3-upload-*")
	if err != nil {
		return Info{}, fmt.Errorf("%w: create upload staging file", ErrBackendFailure)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), reader)
	if err != nil {
		cleanup()
		if ctxErr := ctxCheck(); ctxErr != nil {
			return Info{}, ctxErr
		}
		return Info{}, fmt.Errorf("%w: stage upload body", ErrBackendUnavailable)
	}
	if err := ctxCheck(); err != nil {
		cleanup()
		return Info{}, err
	}
	actual := hex.EncodeToString(hasher.Sum(nil))
	if actual != expectedSHA256 {
		cleanup()
		return Info{}, ErrDigestMismatch
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return Info{}, fmt.Errorf("%w: close upload staging file", ErrBackendFailure)
	}
	defer os.Remove(tmpPath)
	bodyFactory := func() (io.ReadCloser, error) {
		file, err := os.Open(tmpPath)
		if err != nil {
			return nil, err
		}
		return file, nil
	}
	resp, err := s.doRequest(ctx, http.MethodPut, s.objectURL(expectedSHA256), bodyFactory, written, expectedSHA256,
		map[string]string{"Content-Type": "application/octet-stream"})
	if err != nil {
		return Info{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Info{}, mapS3StatusError(resp)
	}
	modTime := s.clock().UTC()
	if raw := resp.Header.Get("Last-Modified"); raw != "" {
		if parsed, parseErr := http.ParseTime(raw); parseErr == nil {
			modTime = parsed.UTC()
		}
	}
	return Info{SHA256: expectedSHA256, SizeBytes: written, ModTime: modTime}, nil
}

// Stat reports immutable object metadata via S3 HEAD.
func (s *S3) Stat(ctx context.Context, digest string) (Info, error) {
	if err := s.validateDigest(digest); err != nil {
		return Info{}, err
	}
	resp, err := s.doRequest(ctx, http.MethodHead, s.objectURL(digest), nil, 0, emptyPayloadSHA256, nil)
	if err != nil {
		return Info{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Info{}, ErrObjectNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Info{}, mapS3StatusError(resp)
	}
	if resp.ContentLength < 0 {
		return Info{}, fmt.Errorf("%w: s3 object content length is missing", ErrBackendFailure)
	}
	modTime := time.Time{}
	if raw := resp.Header.Get("Last-Modified"); raw != "" {
		if parsed, parseErr := http.ParseTime(raw); parseErr == nil {
			modTime = parsed.UTC()
		}
	}
	return Info{SHA256: digest, SizeBytes: resp.ContentLength, ModTime: modTime}, nil
}

// Open streams immutable object content from S3.
func (s *S3) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	if err := s.validateDigest(digest); err != nil {
		return nil, err
	}
	resp, err := s.doRequest(ctx, http.MethodGet, s.objectURL(digest), nil, 0, emptyPayloadSHA256, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, ErrObjectNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, mapS3StatusError(resp)
	}
	return resp.Body, nil
}

// Read returns the full immutable object content and verifies its SHA-256.
func (s *S3) Read(ctx context.Context, digest string) ([]byte, error) {
	reader, err := s.Open(ctx, digest)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	content, err := io.ReadAll(reader)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("%w: read object body", ErrBackendUnavailable)
	}
	sum := sha256.Sum256(content)
	if hex.EncodeToString(sum[:]) != digest {
		return nil, ErrObjectCorrupt
	}
	return content, nil
}

// Delete removes an object and maps missing objects to ErrObjectNotFound.
func (s *S3) Delete(ctx context.Context, digest string) error {
	if err := s.validateDigest(digest); err != nil {
		return err
	}
	if _, err := s.Stat(ctx, digest); err != nil {
		return err
	}
	resp, err := s.doRequest(ctx, http.MethodDelete, s.objectURL(digest), nil, 0, emptyPayloadSHA256, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrObjectNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mapS3StatusError(resp)
	}
	return nil
}

type s3ListBucketResult struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
}

// List returns content-addressed objects ordered deterministically by digest.
func (s *S3) List(ctx context.Context) ([]Info, error) {
	objects := make([]Info, 0)
	seen := map[string]struct{}{}
	continuation := ""
	for page := 0; page < 100000; page++ {
		query := map[string]string{"list-type": "2"}
		if continuation != "" {
			query["continuation-token"] = continuation
		}
		u := s.bucketURL()
		u.RawQuery = canonicalQueryString(query)
		resp, err := s.doRequest(ctx, http.MethodGet, u, nil, 0, emptyPayloadSHA256, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			return nil, fmt.Errorf("%w: s3 bucket not found", ErrBackendFailure)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			defer resp.Body.Close()
			return nil, mapS3StatusError(resp)
		}
		var result s3ListBucketResult
		decodeErr := decodeS3XML(resp.Body, &result)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("%w: decode s3 list response", ErrBackendFailure)
		}
		for _, entry := range result.Contents {
			parts := strings.Split(entry.Key, "/")
			if len(parts) != 2 || len(parts[0]) != 2 || !digestPattern.MatchString(parts[1]) || parts[1][:2] != parts[0] {
				continue
			}
			if entry.Size < 0 {
				return nil, fmt.Errorf("%w: s3 list returned negative object size", ErrBackendFailure)
			}
			if _, exists := seen[parts[1]]; exists {
				return nil, fmt.Errorf("%w: s3 list returned duplicate object", ErrBackendFailure)
			}
			seen[parts[1]] = struct{}{}
			modTime := time.Time{}
			if parsed, parseErr := time.Parse(time.RFC3339Nano, entry.LastModified); parseErr == nil {
				modTime = parsed.UTC()
			}
			objects = append(objects, Info{SHA256: parts[1], SizeBytes: entry.Size, ModTime: modTime})
		}
		if !result.IsTruncated {
			break
		}
		if result.NextContinuationToken == "" || result.NextContinuationToken == continuation {
			return nil, fmt.Errorf("%w: s3 list pagination did not advance", ErrBackendFailure)
		}
		continuation = result.NextContinuationToken
	}
	sortInfos(objects)
	return objects, nil
}

func mapS3StatusError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	code, message := parseS3ErrorXML(body)
	if resp.StatusCode == http.StatusNotFound {
		if code == "NoSuchKey" || code == "NotFound" || code == "" {
			return ErrObjectNotFound
		}
	}
	statusErr := &s3StatusError{Status: resp.StatusCode, Code: code, Message: message}
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return fmt.Errorf("%w: %w", ErrBackendUnavailable, statusErr)
	}
	return fmt.Errorf("%w: %w", ErrBackendFailure, statusErr)
}

func isRetryableStatus(status int) bool {
	return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status == http.StatusInternalServerError ||
		status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

func (s *S3) sleepBeforeRetry(ctx context.Context, attempt int) error {
	delay := s.retryBaseDelay * time.Duration(1<<uint(attempt))
	if delay > time.Second {
		delay = time.Second
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *S3) doRequest(ctx context.Context, method string, u *url.URL, bodyFactory func() (io.ReadCloser, error), contentLength int64, payloadHash string, extraHeaders map[string]string) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt <= s.cfg.Retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var body io.ReadCloser
		if bodyFactory != nil {
			var err error
			body, err = bodyFactory()
			if err != nil {
				return nil, fmt.Errorf("%w: open request body", ErrBackendFailure)
			}
		} else {
			body = http.NoBody
		}
		requestURL := *u
		req, err := http.NewRequestWithContext(ctx, method, requestURL.String(), body)
		if err != nil {
			if body != nil {
				body.Close()
			}
			return nil, fmt.Errorf("%w: build s3 request", ErrBackendFailure)
		}
		if bodyFactory != nil {
			req.ContentLength = contentLength
			req.GetBody = bodyFactory
		}
		for key, value := range extraHeaders {
			req.Header.Set(key, value)
		}
		s.signRequest(req, payloadHash)
		resp, doErr := s.client.Do(req)
		if doErr != nil {
			if body != nil {
				body.Close()
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = fmt.Errorf("%w: s3 request failed", ErrBackendUnavailable)
			if attempt < s.cfg.Retries {
				if sleepErr := s.sleepBeforeRetry(ctx, attempt); sleepErr != nil {
					return nil, sleepErr
				}
				continue
			}
			return nil, lastErr
		}
		if isRetryableStatus(resp.StatusCode) && attempt < s.cfg.Retries {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if sleepErr := s.sleepBeforeRetry(ctx, attempt); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}
		return resp, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("%w: s3 request failed", ErrBackendUnavailable)
}
