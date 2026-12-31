package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestLargeFileTransferMemoryBounded(t *testing.T) {
	if os.Getenv("PARAMETRON_LARGE_TRANSFER") != "1" {
		t.Skip("set PARAMETRON_LARGE_TRANSFER=1 to run the 512 MiB streaming transfer test")
	}
	const size int64 = 512 << 20
	const maxHeapGrowth = 64 << 20
	block := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB

	hasher := sha256.New()
	remaining := size
	for remaining > 0 {
		chunk := int64(len(block))
		if chunk > remaining {
			chunk = remaining
		}
		_, _ = hasher.Write(block[:chunk])
		remaining -= chunk
	}
	digest := hex.EncodeToString(hasher.Sum(nil))

	var getCount, putCount atomic.Int32
	var uploadedBytes atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			getCount.Add(1)
			w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
			remaining := size
			for remaining > 0 {
				chunk := int64(len(block))
				if chunk > remaining {
					chunk = remaining
				}
				if _, err := w.Write(block[:chunk]); err != nil {
					return
				}
				remaining -= chunk
			}
		case http.MethodPut:
			putCount.Add(1)
			if r.ContentLength != size {
				w.WriteHeader(http.StatusLengthRequired)
				return
			}
			written, err := io.Copy(io.Discard, r.Body)
			if err != nil || written != size {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			uploadedBytes.Store(written)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	workspace := t.TempDir()
	destination := filepath.Join(workspace, "large.bin")
	client := &Client{BaseURL: server.URL, HTTP: server.Client()}

	runtime.GC()
	debug.FreeOSMemory()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)
	var peak atomic.Int64
	peak.Store(int64(baseline.HeapAlloc))
	stopSampler := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopSampler:
				return
			case <-ticker.C:
				var stats runtime.MemStats
				runtime.ReadMemStats(&stats)
				current := int64(stats.HeapAlloc)
				for {
					old := peak.Load()
					if current <= old || peak.CompareAndSwap(old, current) {
						break
					}
				}
			}
		}
	}()

	started := time.Now()
	if err := client.DownloadFileToFile(context.Background(), "/large", destination, digest, size); err != nil {
		close(stopSampler)
		t.Fatalf("large DownloadFileToFile: %v", err)
	}
	source, err := PrepareUploadFile(destination)
	if err != nil {
		close(stopSampler)
		t.Fatalf("PrepareUploadFile large: %v", err)
	}
	if source.SHA256 != digest || source.SizeBytes != size {
		close(stopSampler)
		t.Fatalf("large source digest/size = %s/%d, want %s/%d", source.SHA256, source.SizeBytes, digest, size)
	}
	if err := client.UploadFile(context.Background(), "/large-upload", source); err != nil {
		close(stopSampler)
		t.Fatalf("large UploadFile: %v", err)
	}
	close(stopSampler)
	<-samplerDone
	elapsed := time.Since(started)

	if getCount.Load() != 1 || putCount.Load() != 1 || uploadedBytes.Load() != size {
		t.Fatalf("large transfer requests get=%d put=%d bytes=%d", getCount.Load(), putCount.Load(), uploadedBytes.Load())
	}
	info, err := os.Stat(destination)
	if err != nil || info.Size() != size {
		t.Fatalf("large downloaded file size=%d err=%v", info.Size(), err)
	}
	growth := peak.Load() - int64(baseline.HeapAlloc)
	t.Logf("large transfer elapsed=%v heap baseline=%d peak=%d growth=%d", elapsed, baseline.HeapAlloc, peak.Load(), growth)
	if growth >= maxHeapGrowth {
		t.Fatalf("runner heap growth = %d bytes, want < %d bytes", growth, maxHeapGrowth)
	}
}
