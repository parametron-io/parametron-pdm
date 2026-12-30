package runner

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// DefaultTransferIdleTimeout is how long a transfer may make no progress
	// before it is retried/failed. There is no fixed total transfer duration.
	DefaultTransferIdleTimeout = 60 * time.Second
	maxTransferAttempts        = 3
	transferReadBufferBytes    = 32 * 1024
)

var (
	errTransferIdleTimeout    = errors.New("transfer made no progress before idle timeout")
	errTransferFileChanged    = errors.New("upload source file changed")
	errTransferTooManyBytes   = errors.New("download exceeded announced size")
	errTransferSizeMismatch   = errors.New("download size mismatch")
	errTransferDigestMismatch = errors.New("download sha256 mismatch")
)

type transferHTTPError struct {
	Status int
	Body   string
}

func (e *transferHTTPError) Error() string {
	return fmt.Sprintf("transfer refused with status %d: %s", e.Status, e.Body)
}

func isRetryableTransferError(err error) bool {
	var httpErr *transferHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Status >= 500
	}
	if errors.Is(err, errTransferFileChanged) {
		return false
	}
	return true
}

type transferWatchdog struct {
	mu      sync.Mutex
	timer   *time.Timer
	idle    time.Duration
	stopped bool
	cancel  context.CancelCauseFunc
}

func newTransferWatchdog(parent context.Context, idle time.Duration) (*transferWatchdog, context.Context) {
	if idle <= 0 {
		idle = DefaultTransferIdleTimeout
	}
	ctx, cancel := context.WithCancelCause(parent)
	watchdog := &transferWatchdog{idle: idle, cancel: cancel}
	watchdog.timer = time.AfterFunc(idle, func() {
		watchdog.mu.Lock()
		stopped := watchdog.stopped
		watchdog.mu.Unlock()
		if !stopped {
			cancel(errTransferIdleTimeout)
		}
	})
	return watchdog, ctx
}

func (w *transferWatchdog) reset() {
	w.mu.Lock()
	if !w.stopped {
		w.timer.Reset(w.idle)
	}
	w.mu.Unlock()
}

func (w *transferWatchdog) stop() {
	w.mu.Lock()
	if !w.stopped {
		w.stopped = true
		w.timer.Stop()
	}
	w.mu.Unlock()
	w.cancel(context.Canceled)
}

func transferContextError(parent, attempt context.Context, err error) error {
	if parent.Err() != nil {
		return parent.Err()
	}
	if errors.Is(context.Cause(attempt), errTransferIdleTimeout) {
		return errTransferIdleTimeout
	}
	return err
}

func (c *Client) transferIdleTimeout() time.Duration {
	if c != nil && c.TransferIdleTimeout > 0 {
		return c.TransferIdleTimeout
	}
	return DefaultTransferIdleTimeout
}

// DownloadFileToFile streams downloadURL into destination, verifies exact size
// and SHA-256, and renames the temporary workspace file into place only on
// success. Broken transfers retry up to three times from the beginning.
func (c *Client) DownloadFileToFile(ctx context.Context, downloadURL, destination, expectedSHA256 string, expectedSize int64) error {
	if expectedSize < 0 {
		return fmt.Errorf("download %s failed: invalid expected size", destination)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return fmt.Errorf("download %s failed: create directory", destination)
	}
	var lastErr error
	for attempt := 1; attempt <= maxTransferAttempts; attempt++ {
		err := c.downloadFileAttempt(ctx, downloadURL, destination, expectedSHA256, expectedSize)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isRetryableTransferError(err) {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("download %s failed after %d attempts: %w", destination, maxTransferAttempts, lastErr)
}

func (c *Client) downloadFileAttempt(ctx context.Context, downloadURL, destination, expectedSHA256 string, expectedSize int64) error {
	watchdog, attemptCtx := newTransferWatchdog(ctx, c.transferIdleTimeout())
	defer watchdog.stop()
	request, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, c.resolveURL(downloadURL), nil)
	if err != nil {
		return fmt.Errorf("build download request: %w", err)
	}
	response, err := c.httpClient().Do(request)
	if err != nil {
		return transferContextError(ctx, attemptCtx, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		return &transferHTTPError{Status: response.StatusCode, Body: string(bytes.TrimSpace(body))}
	}
	watchdog.reset()
	if response.ContentLength >= 0 && response.ContentLength != expectedSize {
		if response.ContentLength > expectedSize {
			return errTransferTooManyBytes
		}
		return errTransferSizeMismatch
	}

	tempFile, err := os.CreateTemp(filepath.Dir(destination), ".parametron-download-*")
	if err != nil {
		return fmt.Errorf("create download temporary file: %w", err)
	}
	tempPath := tempFile.Name()
	committed := false
	defer func() {
		_ = tempFile.Close()
		if !committed {
			_ = os.Remove(tempPath)
		}
	}()

	hasher := sha256.New()
	limited := io.LimitReader(response.Body, expectedSize+1)
	buffer := make([]byte, transferReadBufferBytes)
	var total int64
	for {
		n, readErr := limited.Read(buffer)
		if n > 0 {
			watchdog.reset()
			if total+int64(n) > expectedSize {
				return errTransferTooManyBytes
			}
			if _, err := tempFile.Write(buffer[:n]); err != nil {
				return fmt.Errorf("write temporary download file: %w", err)
			}
			_, _ = hasher.Write(buffer[:n])
			total += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return transferContextError(ctx, attemptCtx, readErr)
		}
	}
	if total != expectedSize {
		return errTransferSizeMismatch
	}
	if hex.EncodeToString(hasher.Sum(nil)) != expectedSHA256 {
		return errTransferDigestMismatch
	}
	if err := tempFile.Close(); err != nil {
		return fmt.Errorf("close temporary download file: %w", err)
	}
	if err := os.Chmod(tempPath, 0o644); err != nil {
		return fmt.Errorf("chmod temporary download file: %w", err)
	}
	if err := os.Rename(tempPath, destination); err != nil {
		return fmt.Errorf("commit downloaded file: %w", err)
	}
	committed = true
	return nil
}

// UploadFileSource is a stable snapshot of one local file prepared for upload:
// its SHA-256, MD5, and exact size were computed before the transfer, and the
// file identity is checked before and after each streaming attempt.
type UploadFileSource struct {
	Path      string
	SHA256    string
	SizeBytes int64

	md5sum  [md5.Size]byte
	info    os.FileInfo
	modTime time.Time
}

// PrepareUploadFile computes SHA-256, MD5, and size by streaming the file once.
func PrepareUploadFile(path string) (UploadFileSource, error) {
	file, err := os.Open(path)
	if err != nil {
		return UploadFileSource{}, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return UploadFileSource{}, err
	}
	if !before.Mode().IsRegular() {
		return UploadFileSource{}, fmt.Errorf("upload source is not a regular file")
	}
	sha := sha256.New()
	md5Hasher := md5.New()
	written, err := io.Copy(io.MultiWriter(sha, md5Hasher), file)
	if err != nil {
		return UploadFileSource{}, err
	}
	after, err := file.Stat()
	if err != nil {
		return UploadFileSource{}, err
	}
	if written != before.Size() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || !os.SameFile(before, after) {
		return UploadFileSource{}, errTransferFileChanged
	}
	var md5sum [md5.Size]byte
	copy(md5sum[:], md5Hasher.Sum(nil))
	return UploadFileSource{
		Path: path, SHA256: hex.EncodeToString(sha.Sum(nil)), SizeBytes: written,
		md5sum: md5sum, info: before, modTime: before.ModTime(),
	}, nil
}

func (s UploadFileSource) verifyUnchanged() error {
	current, err := os.Stat(s.Path)
	if err != nil {
		return fmt.Errorf("%w: %v", errTransferFileChanged, err)
	}
	if !current.Mode().IsRegular() || !os.SameFile(s.info, current) ||
		current.Size() != s.SizeBytes || !current.ModTime().Equal(s.info.ModTime()) {
		return errTransferFileChanged
	}
	return nil
}

func (s UploadFileSource) openVerified() (*os.File, error) {
	if err := s.verifyUnchanged(); err != nil {
		return nil, err
	}
	file, err := os.Open(s.Path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errTransferFileChanged, err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(s.info, info) ||
		info.Size() != s.SizeBytes || !info.ModTime().Equal(s.info.ModTime()) {
		_ = file.Close()
		return nil, errTransferFileChanged
	}
	return file, nil
}

type progressReader struct {
	reader io.Reader
	reset  func()
	hasher hash.Hash
	count  int64
}

func (r *progressReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	if n > 0 {
		r.reset()
		r.count += int64(n)
		_, _ = r.hasher.Write(buffer[:n])
	}
	return n, err
}

// UploadFile streams a prepared local file to a presigned PUT URL with exact
// Content-Length. A file that changes between preparation and upload fails
// without being stored; broken transfers retry up to three times.
func (c *Client) UploadFile(ctx context.Context, uploadURL string, source UploadFileSource) error {
	var lastErr error
	for attempt := 1; attempt <= maxTransferAttempts; attempt++ {
		err := c.uploadFileAttempt(ctx, uploadURL, source)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isRetryableTransferError(err) {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("upload failed after %d attempts: %w", maxTransferAttempts, lastErr)
}

func (c *Client) uploadFileAttempt(ctx context.Context, uploadURL string, source UploadFileSource) error {
	file, err := source.openVerified()
	if err != nil {
		return err
	}
	defer file.Close()
	// Confirm the bytes about to be streamed still match the digest the upload
	// target was requested with, even when a same-size edit kept size/modtime
	// unchanged at filesystem timestamp resolution.
	preHash := sha256.New()
	preparedBytes, err := io.Copy(preHash, file)
	if err != nil {
		return fmt.Errorf("verify upload source: %w", err)
	}
	if preparedBytes != source.SizeBytes || hex.EncodeToString(preHash.Sum(nil)) != source.SHA256 {
		return errTransferFileChanged
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind upload source: %w", err)
	}
	afterHash, err := file.Stat()
	if err != nil {
		return fmt.Errorf("stat upload source: %w", err)
	}
	if !afterHash.Mode().IsRegular() || !os.SameFile(source.info, afterHash) ||
		afterHash.Size() != source.SizeBytes || !afterHash.ModTime().Equal(source.info.ModTime()) {
		return errTransferFileChanged
	}
	watchdog, attemptCtx := newTransferWatchdog(ctx, c.transferIdleTimeout())
	defer watchdog.stop()
	hasher := sha256.New()
	reader := &progressReader{
		reader: io.LimitReader(file, source.SizeBytes),
		reset:  watchdog.reset,
		hasher: hasher,
	}
	request, err := http.NewRequestWithContext(attemptCtx, http.MethodPut, c.resolveURL(uploadURL), reader)
	if err != nil {
		return fmt.Errorf("build upload request: %w", err)
	}
	request.ContentLength = source.SizeBytes
	request.Header.Set("Content-Type", "application/octet-stream")
	request.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(source.md5sum[:]))
	response, err := c.httpClient().Do(request)
	if err != nil {
		return transferContextError(ctx, attemptCtx, err)
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &transferHTTPError{Status: response.StatusCode, Body: string(bytes.TrimSpace(payload))}
	}
	if err := source.verifyUnchanged(); err != nil {
		return err
	}
	if reader.count != source.SizeBytes || hex.EncodeToString(hasher.Sum(nil)) != source.SHA256 {
		return errTransferFileChanged
	}
	return nil
}

// UploadObject uploads in-memory bytes to a presigned PUT URL with exact
// Content-Length, idle timeout, and bounded retry behavior. File-backed runner
// outputs use UploadFile instead.
func (c *Client) UploadObject(ctx context.Context, uploadURL string, data []byte) error {
	var lastErr error
	for attempt := 1; attempt <= maxTransferAttempts; attempt++ {
		err := c.uploadBytesAttempt(ctx, uploadURL, data)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isRetryableTransferError(err) {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("upload failed after %d attempts: %w", maxTransferAttempts, lastErr)
}

func (c *Client) uploadBytesAttempt(ctx context.Context, uploadURL string, data []byte) error {
	watchdog, attemptCtx := newTransferWatchdog(ctx, c.transferIdleTimeout())
	defer watchdog.stop()
	reader := &progressReader{reader: bytes.NewReader(data), reset: watchdog.reset, hasher: sha256.New()}
	request, err := http.NewRequestWithContext(attemptCtx, http.MethodPut, c.resolveURL(uploadURL), reader)
	if err != nil {
		return fmt.Errorf("build upload request: %w", err)
	}
	request.ContentLength = int64(len(data))
	request.Header.Set("Content-Type", "application/octet-stream")
	md5sum := md5.Sum(data)
	request.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(md5sum[:]))
	response, err := c.httpClient().Do(request)
	if err != nil {
		return transferContextError(ctx, attemptCtx, err)
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return &transferHTTPError{Status: response.StatusCode, Body: string(bytes.TrimSpace(payload))}
	}
	return nil
}

// DownloadFile fetches a presigned workspace file URL into memory for legacy
// callers. Workspace materialization uses DownloadFileToFile so large files
// never accumulate in memory.
func (c *Client) DownloadFile(ctx context.Context, downloadURL string) ([]byte, error) {
	var lastErr error
	for attempt := 1; attempt <= maxTransferAttempts; attempt++ {
		data, err := c.downloadBytesAttempt(ctx, downloadURL)
		if err == nil {
			return data, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !isRetryableTransferError(err) {
			return nil, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("download failed after %d attempts: %w", maxTransferAttempts, lastErr)
}

func (c *Client) downloadBytesAttempt(ctx context.Context, downloadURL string) ([]byte, error) {
	watchdog, attemptCtx := newTransferWatchdog(ctx, c.transferIdleTimeout())
	defer watchdog.stop()
	request, err := http.NewRequestWithContext(attemptCtx, http.MethodGet, c.resolveURL(downloadURL), nil)
	if err != nil {
		return nil, fmt.Errorf("build download request: %w", err)
	}
	response, err := c.httpClient().Do(request)
	if err != nil {
		return nil, transferContextError(ctx, attemptCtx, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return nil, &transferHTTPError{Status: response.StatusCode, Body: string(bytes.TrimSpace(payload))}
	}
	var buffer bytes.Buffer
	reader := &progressReader{reader: response.Body, reset: watchdog.reset, hasher: sha256.New()}
	if _, err := io.Copy(&buffer, reader); err != nil {
		return nil, transferContextError(ctx, attemptCtx, err)
	}
	return buffer.Bytes(), nil
}
